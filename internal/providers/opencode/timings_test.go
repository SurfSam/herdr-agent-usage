package opencode

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/senna-lang/herdr-agent-usage/internal/provider"
	_ "modernc.org/sqlite"
)

func TestResponseTimingsFromRows(t *testing.T) {
	msgs := []TimingMessageRow{
		{ID: "u1", TimeCreated: 900, Data: `{"role":"user","time":{"created":900}}`},
		{ID: "m1", TimeCreated: 1, Data: `{"role":"assistant","modelID":"glm-5","time":{"created":1000,"completed":3000},"tokens":{"input":10,"output":20,"reasoning":5,"cache":{"read":100,"write":7}}}`},
		{ID: "m1", TimeCreated: 1, Data: `{"role":"assistant","time":{"created":1000,"completed":3000}}`},
		{ID: "m2", TimeCreated: 4000, Data: `{"role":"assistant","modelID":"glm-5","time":{},"tokens":{"input":1,"output":0}}`},
		{ID: "m3", TimeCreated: 5000, Data: `{"role":"assistant","time":{"created":5000},"error":{"name":"MessageAbortedError"}}`},
		{ID: "m4", TimeCreated: 6000, Data: `{"role":"assistant","time":{"created":6000,"completed":7000}}`},
	}
	parts := []TimingPartRow{
		{MessageID: "m1", Data: `{"type":"step-start","time":{"start":1001}}`},
		{MessageID: "m1", Data: `{"type":"tool","time":{"start":1002}}`},
		{MessageID: "m1", Data: `{"type":"text","time":{"start":1500,"end":2900}}`},
		{MessageID: "m1", Data: `{"type":"reasoning","time":{"start":1200,"end":1400}}`},
		{MessageID: "m1", Data: `{"type":"text","time":{"start":500}}`},
		{MessageID: "m2", Data: `{"type":"text","time":{"start":4200}}`},
	}
	got := ResponseTimingsFromRows(msgs, parts)
	if len(got) != 3 {
		t.Fatalf("got %+v", got)
	}
	m1 := got[0]
	if m1.ID != "m1" || m1.Model != "glm-5" || m1.StartedMs != 1000 || m1.FirstTokenMs != 1200 ||
		m1.CompletedMs != 3000 || m1.InputTokens != 117 || m1.OutputTokens != 25 {
		t.Fatalf("m1 %+v", m1)
	}
	m2 := got[1]
	if m2.ID != "m2" || m2.StartedMs != 4000 || m2.CompletedMs != 0 || m2.FirstTokenMs != 4200 {
		t.Fatalf("m2 in flight %+v", m2)
	}
	m4 := got[2]
	if m4.ID != "m4" || m4.FirstTokenMs != 0 || m4.CompletedMs != 7000 {
		t.Fatalf("m4 %+v", m4)
	}
}

func TestResolveOpenCodeTimings(t *testing.T) {
	for _, withPart := range []bool{true, false} {
		dbPath := filepath.Join(t.TempDir(), "opencode.db")
		t.Setenv("OPENCODE_DB", dbPath)
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		schema := `
			CREATE TABLE session (id TEXT PRIMARY KEY, directory TEXT NOT NULL, time_updated INTEGER NOT NULL, time_archived INTEGER);
			CREATE TABLE message (id TEXT PRIMARY KEY, session_id TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL, data TEXT NOT NULL);
			INSERT INTO session VALUES ('ses_a', '/proj', 100, NULL);
			INSERT INTO message VALUES ('old', 'ses_a', 1, 1, '{"role":"assistant","time":{"created":100,"completed":200}}');
			INSERT INTO message VALUES ('new', 'ses_a', 2, 2, '{"role":"assistant","time":{"created":1000,"completed":2000},"tokens":{"input":3,"output":4}}');
			INSERT INTO message VALUES ('live', 'ses_a', 3, 3, '{"role":"assistant","time":{"created":3000}}');
			INSERT INTO message VALUES ('other', 'ses_b', 3, 3, '{"role":"assistant","time":{"created":3000}}');`
		if withPart {
			schema += `
			CREATE TABLE part (id TEXT PRIMARY KEY, message_id TEXT NOT NULL, session_id TEXT NOT NULL, time_created INTEGER NOT NULL, time_updated INTEGER NOT NULL, data TEXT NOT NULL);
			INSERT INTO part VALUES ('p1', 'new', 'ses_a', 1, 1, '{"type":"text","time":{"start":1300,"end":1900}}');`
		}
		if _, err := db.Exec(schema); err != nil {
			t.Fatal(err)
		}
		db.Close()

		cwd := "/proj"
		got := Provider.ResolveResponseTimings(provider.UsageResolveInput{Cwd: &cwd}, 500)
		if len(got) != 2 || got[0].ID != "new" || got[1].ID != "live" || got[1].CompletedMs != 0 {
			t.Fatalf("withPart=%v got %+v", withPart, got)
		}
		wantFirst := int64(0)
		if withPart {
			wantFirst = 1300
		}
		if got[0].FirstTokenMs != wantFirst || got[0].OutputTokens != 4 {
			t.Fatalf("withPart=%v got %+v", withPart, got[0])
		}
	}
}
