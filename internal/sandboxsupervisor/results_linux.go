//go:build linux

package sandboxsupervisor

import (
	"encoding/json"
	"slices"
	"sync"
)

// Reservations bound both metadata and retained output across all Sandboxes,
// including results whose Init has been lost. No old result is silently evicted.
const (
	maximumRetainedExecutionResults = 64
	maximumRetainedOutputBytes      = 128 << 20
)

type executionResultReference struct {
	SandboxID   string `json:"sandbox_id"`
	ExecutionID string `json:"execution_id"`
}

type executionResultSlot struct {
	reservedBytes           int
	extractionReservedBytes int
	result                  *ExecutePythonResult // nil until the complete immutable snapshot is published
}

type executionResultStore struct {
	mu            sync.Mutex
	slots         map[executionResultReference]executionResultSlot
	reservedBytes int
}

func (store *executionResultStore) reserve(reference executionResultReference, outputBytes, extractionBytes int) ErrorCode {
	bytes := outputBytes + extractionBytes
	store.mu.Lock()
	defer store.mu.Unlock()
	if _, exists := store.slots[reference]; exists {
		return ErrorCodeExecutionExists
	}
	if len(store.slots) >= maximumRetainedExecutionResults || bytes > maximumRetainedOutputBytes-store.reservedBytes {
		return ErrorCodeResultCapacity
	}
	if store.slots == nil {
		store.slots = make(map[executionResultReference]executionResultSlot)
	}
	store.slots[reference] = executionResultSlot{reservedBytes: bytes, extractionReservedBytes: extractionBytes}
	store.reservedBytes += bytes
	return ""
}

func (store *executionResultStore) finish(reference executionResultReference, result *ExecutePythonResult) {
	store.mu.Lock()
	defer store.mu.Unlock()
	slot, exists := store.slots[reference]
	if !exists {
		return
	}
	if result == nil {
		store.reservedBytes -= slot.reservedBytes
		delete(store.slots, reference)
		return
	}
	snapshot := *result
	// Ownership of the decoded output slices transfers to this immutable
	// snapshot. No internal caller mutates them; public reads decode fresh JSON.
	unused := slot.extractionReservedBytes - int(extractedOutputBytes(result.Outputs))
	slot.reservedBytes -= unused
	store.reservedBytes -= unused
	slot.extractionReservedBytes = 0
	slot.result = &snapshot
	store.slots[reference] = slot
}

func (store *executionResultStore) read(reference executionResultReference) (*ExecutePythonResult, ErrorCode) {
	store.mu.Lock()
	defer store.mu.Unlock()
	slot, exists := store.slots[reference]
	if !exists {
		return nil, ErrorCodeResultNotFound
	}
	if slot.result == nil {
		return nil, ErrorCodeResultNotReady
	}
	snapshot := *slot.result
	return &snapshot, ""
}

func (store *executionResultStore) removeSandbox(sandboxID string) {
	store.mu.Lock()
	defer store.mu.Unlock()
	for reference, slot := range store.slots {
		if reference.SandboxID == sandboxID {
			store.reservedBytes -= slot.reservedBytes
			delete(store.slots, reference)
		}
	}
}

// Acknowledged IDs prevent replay without pinning stdout, stderr or files.
// A live Sandbox may acknowledge at most 64 IDs (Agent Runs use at most 8).
func (creator *sandboxCreator) acknowledge(reference executionResultReference) ErrorCode {
	creator.mu.Lock()
	sandbox := creator.active[reference.SandboxID]
	if sandbox == nil || sandbox.terminating {
		creator.mu.Unlock()
		return ErrorCodeSandboxNotFound
	}
	locked := sandbox.execution.TryLock()
	creator.mu.Unlock()
	if !locked {
		return ErrorCodeSandboxBusy
	}
	defer sandbox.execution.Unlock()
	if slices.Contains(sandbox.acknowledged, reference.ExecutionID) {
		return ""
	}
	store := &creator.results
	store.mu.Lock()
	defer store.mu.Unlock()
	slot, ok := store.slots[reference]
	if !ok {
		return ErrorCodeResultNotFound
	}
	if slot.result == nil {
		return ErrorCodeResultNotReady
	}
	if len(sandbox.acknowledged) >= maximumRetainedExecutionResults {
		return ErrorCodeResultCapacity
	}
	sandbox.acknowledged = append(sandbox.acknowledged, reference.ExecutionID)
	store.reservedBytes -= slot.reservedBytes
	delete(store.slots, reference)
	return ""
}

func (service *server) resultResponse(requestID string, raw json.RawMessage, operation string) responseEnvelope {
	var reference executionResultReference
	if err := decodeStrictJSON(raw, &reference, "sandbox_id", "execution_id"); err != nil || reference.SandboxID == "" || reference.ExecutionID == "" {
		return protocolErrorResponse(requestID, ErrorCodeMalformedRequest)
	}
	if !validOpaqueIdentifier(reference.SandboxID) || !validOpaqueIdentifier(reference.ExecutionID) {
		return protocolErrorResponse(requestID, ErrorCodeInvalidReference)
	}
	if !service.creator.enabled() {
		return protocolErrorResponse(requestID, ErrorCodeOperationUnavailable)
	}
	if operation == OperationAcknowledgeResult {
		if code := service.creator.acknowledge(reference); code != "" {
			return protocolErrorResponse(requestID, code)
		}
		return responseEnvelope{Schema: ResponseSchemaV1, RequestID: requestID, Result: reference}
	}
	// Reads neither contact Init nor acquire operation.own cancellation rights.
	result, code := service.creator.results.read(reference)
	if code != "" {
		return protocolErrorResponse(requestID, code)
	}
	return responseEnvelope{Schema: ResponseSchemaV1, RequestID: requestID, Result: result}
}
