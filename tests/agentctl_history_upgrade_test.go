package workspace_test

import (
	"context"
	"fmt"
	"io/fs"
	"testing"
	"testing/fstest"

	"github.com/TH1NKING/Build-your-own-Docker-with-Go/internal/migrations"
	"github.com/jackc/pgx/v5"
)

// Upgrade a drained v10 installation. Use fixed versions so a missing
// recovery migration cannot silently lower both the input and expectation.
func TestAgentctlMigrationPreservesDrainedRun(t *testing.T) {
	db := migrationDatabase(t)
	ctx := t.Context()
	files := fstest.MapFS{}
	add := func(version int) {
		t.Helper()
		names, err := fs.Glob(migrations.Bundled(), fmt.Sprintf("%04d_*.sql", version))
		if err != nil || len(names) != 1 {
			t.Fatalf("migration %d: %v %v", version, names, err)
		}
		data, err := fs.ReadFile(migrations.Bundled(), names[0])
		if err != nil {
			t.Fatal(err)
		}
		files[names[0]] = &fstest.MapFile{Data: data}
	}
	migrate := func(version, applied int) {
		t.Helper()
		got, err := migrations.Run(ctx, db, files, false)
		if err != nil || got.Version != version || got.Applied != applied {
			t.Fatalf("want version=%d applied=%d, got %+v %v", version, applied, got, err)
		}
		t.Logf("schema_version=%d applied=%d", got.Version, got.Applied)
	}
	for i := 1; i <= 10; i++ {
		add(i)
	}
	migrate(10, 10)
	conn, err := pgx.Connect(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close(context.Background())
	_, err = conn.Exec(ctx, `
 INSERT INTO control_plane.conversations(id,title) VALUES ('history','v10');
 INSERT INTO control_plane.messages(conversation_id,role,content)
    VALUES ('history','user','question'), ('history','assistant','answer');
 INSERT INTO control_plane.worker_nodes(id,credential_sha256,expires_at)
    VALUES ('old-worker',decode(repeat('aa',32),'hex'),now());
 INSERT INTO control_plane.executions(id,agent_run_id,workload,state,worker_id,generation,lease_expires_at,recovery_until,result,capacity_released)
    VALUES ('old-step','old-run','{}','completed','old-worker',1,now()-interval '1 minute',now(),'{"stdout":"saved"}',true);
 INSERT INTO control_plane.agent_runs(id,conversation_id,input_id,answer_id,state,finished_at,tool_calls,execution_id,execution_ns)
    VALUES ('old-run','history',1,2,'succeeded',now(),1,'old-step',37000000);
 INSERT INTO control_plane.agent_steps(run_id,ordinal,execution_id,decision,tool_result)
    VALUES ('old-run',1,'old-step','{"role":"assistant"}','{"stdout":"saved"}');
 INSERT INTO control_plane.agent_run_events(run_id,payload) VALUES ('old-run','{"type":"finished"}');`)
	if err != nil {
		t.Fatal(err)
	}
	add(11)
	for _, applied := range []int{1, 0} {
		migrate(11, applied)
		var retained bool
		err := conn.QueryRow(ctx, `SELECT c.title='v10' AND q.content='question' AND a.content='answer'
   AND r.state='succeeded' AND r.execution_ns=37000000 AND r.resume_state IS NULL
   AND r.deferred_decision IS NULL AND s.tool_result='{"stdout":"saved"}' AND s.tool_result=e.result
   AND e.progress='completed' AND v.payload='{"type":"finished"}'
   FROM control_plane.agent_runs r JOIN control_plane.conversations c ON c.id=r.conversation_id
   JOIN control_plane.messages q ON q.id=r.input_id JOIN control_plane.messages a ON a.id=r.answer_id
   JOIN control_plane.agent_steps s ON s.run_id=r.id JOIN control_plane.run_executions e ON e.id=s.execution_id
   JOIN control_plane.agent_run_events v ON v.run_id=r.id WHERE r.id='old-run'`).Scan(&retained)
		if err != nil || !retained {
			t.Fatalf("lost v10 history: %v", err)
		}
	}
}
