//go:build linux

package sandboxsupervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
)

type Client struct{ socketPath string }

func NewClient(socketPath string) *Client { return &Client{socketPath: socketPath} }

func (client *Client) InspectSandbox(ctx context.Context, request InspectSandboxRequest) (InspectSandboxResponse, error) {
	var response InspectSandboxResponse
	err := client.exchange(ctx, request.RequestID, OperationInspectSandbox, inspectSandboxParameters{SandboxID: request.SandboxID}, &response)
	return response, err
}

func (client *Client) GetExecutionResult(ctx context.Context, request GetExecutionResultRequest) (GetExecutionResultResponse, error) {
	var response GetExecutionResultResponse
	err := client.exchange(ctx, request.RequestID, OperationGetExecutionResult, executionResultReference{
		SandboxID: request.SandboxID, ExecutionID: request.ExecutionID,
	}, &response)
	return response, err
}

var ErrAckUnavailable = errors.New("local result acknowledgement unavailable")

// AcknowledgeResult releases the local snapshot after the Control Plane has
// confirmed its durable copy. The Execution ID remains reserved.
func (client *Client) AcknowledgeResult(ctx context.Context, request AcknowledgeResultRequest) error {
	ref := executionResultReference{SandboxID: request.SandboxID, ExecutionID: request.ExecutionID}
	var response struct {
		Result *executionResultReference `json:"result"`
		Error  *ProtocolError            `json:"error"`
	}
	if err := client.exchange(ctx, request.RequestID, OperationAcknowledgeResult, ref, &response); err != nil {
		// Retry only broken transport, never a malformed or mismatched reply.
		var netErr net.Error
		if ctx.Err() != nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
			errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
			errors.Is(err, syscall.ECONNREFUSED) || errors.As(err, &netErr) && netErr.Timeout() {
			return fmt.Errorf("%w: %w", ErrAckUnavailable, err)
		}
		return err
	}
	if response.Error != nil {
		if response.Error.Code == ErrorCodeSandboxBusy || response.Error.Code == ErrorCodeResultNotReady {
			return ErrAckUnavailable
		}
		return fmt.Errorf("acknowledge Execution Result: %s", response.Error.Code)
	}
	if response.Result == nil || *response.Result != ref {
		return fmt.Errorf("invalid Execution Result acknowledgement")
	}
	return nil
}

func (client *Client) DestroySandbox(ctx context.Context, request DestroySandboxRequest) (DestroySandboxResponse, error) {
	var response DestroySandboxResponse
	err := client.exchange(ctx, request.RequestID, OperationDestroySandbox, destroySandboxParameters{SandboxID: request.SandboxID}, &response)
	return response, err
}

func (client *Client) CreateSandbox(ctx context.Context, request CreateSandboxRequest) (CreateSandboxResponse, error) {
	var response CreateSandboxResponse
	err := client.exchange(ctx, request.RequestID, OperationCreateSandbox, createSandboxParameters{
		SandboxID: request.SandboxID, ProfileIdentity: request.ProfileIdentity, Attachments: request.Attachments,
	}, &response)
	return response, err
}

func (client *Client) ExecutePython(ctx context.Context, request ExecutePythonRequest) (ExecutePythonResponse, error) {
	var response ExecutePythonResponse
	err := client.exchange(ctx, request.RequestID, OperationExecutePython, executePythonParameters{
		RemainingNS: request.RemainingNS,
		SandboxID:   request.SandboxID, ExecutionID: request.ExecutionID, Source: request.Source, Stdin: request.Stdin, OutputPaths: request.OutputPaths,
	}, &response)
	return response, err
}

func (client *Client) exchange(ctx context.Context, requestID, operation string, parameters any, target any) error {
	raw, err := json.Marshal(parameters)
	if err != nil {
		return fmt.Errorf("encode Sandbox Supervisor parameters: %w", err)
	}
	payload, err := json.Marshal(requestEnvelope{Schema: RequestSchemaV1, RequestID: requestID, Operation: operation, Parameters: raw})
	if err != nil {
		return fmt.Errorf("encode Sandbox Supervisor request: %w", err)
	}
	connection, err := (&net.Dialer{}).DialContext(ctx, "unix", client.socketPath)
	if err != nil {
		return fmt.Errorf("connect to Sandbox Supervisor: %w", err)
	}
	defer connection.Close()
	stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
	defer stop()
	if deadline, ok := ctx.Deadline(); ok {
		if err := connection.SetDeadline(deadline); err != nil {
			return err
		}
	}
	if err := writeFrame(connection, payload, maximumControlMessageSize); err != nil {
		return fmt.Errorf("send Sandbox Supervisor request: %w", err)
	}
	responsePayload, err := readFrame(connection, maximumResultMessageSize)
	if err != nil {
		return fmt.Errorf("receive Sandbox Supervisor response: %w", err)
	}
	var envelope struct {
		Schema    string          `json:"schema"`
		RequestID string          `json:"request_id"`
		Result    json.RawMessage `json:"result"`
		Error     *ProtocolError  `json:"error"`
	}
	if err := decodeStrictJSON(responsePayload, &envelope, "schema", "request_id", "result", "error"); err != nil {
		return err
	}
	hasResult := len(envelope.Result) > 0 && string(envelope.Result) != "null"
	if envelope.Schema != ResponseSchemaV1 || envelope.RequestID != requestID || hasResult == (envelope.Error != nil) {
		return fmt.Errorf("invalid Sandbox Supervisor response identity or outcome")
	}
	if err := json.Unmarshal(responsePayload, target); err != nil {
		return fmt.Errorf("decode Sandbox Supervisor response: %w", err)
	}
	return nil
}
