package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sidequestion"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

func TestMainSessionRollbackAndDeletePG(t *testing.T) {
	f := newSideHTTPFixture(t)
	f.s.chatCancel = map[string]context.CancelCauseFunc{}
	task, err := f.m.CreateTask("Conversation history", "Verify history", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	taskID, _ := strconv.ParseInt(task.ID, 10, 64)
	t.Cleanup(func() { _ = f.m.pg.DeleteTask(taskID) })
	query := "?task=" + task.ID
	chat := "/api/chat" + query
	sessionPath := func(seq int) string {
		return fmt.Sprintf("/api/exploration/main-sessions/%d", seq)
	}
	appendActivity := func(activity db.Activity) int64 {
		t.Helper()
		id, err := task.Store.AppendActivity(activity)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	original := agent.MainSessionID(task.ExpID, db.MainSession{})
	store := transcript.NewStore(filepath.Join(f.m.dir, "transcripts"))
	writer := store.NewWriter(original, "")
	appendTurn := func(text string, legacy bool) int64 {
		t.Helper()
		row := db.Activity{Worker: "mainagent", Kind: "user", Summary: text}
		if !legacy {
			offset, err := mainTranscriptSize(f.m.dir, original)
			if err != nil {
				t.Fatal(err)
			}
			row.Metadata, _ = json.Marshal(mainTurnCheckpoint{Offset: &offset})
		}
		id := appendActivity(row)
		writer.RecordMessage(llm.UserText(text), llm.Usage{})
		writer.RecordMessage(llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("reply " + text)}}, llm.Usage{})
		appendActivity(db.Activity{Worker: "mainagent", Kind: "result", Summary: "reply " + text})
		if writer.Err() != nil {
			t.Fatal(writer.Err())
		}
		return id
	}
	first := appendTurn("first", true)
	second := appendTurn("second", false)
	appendActivity(db.Activity{Worker: "planner", Kind: "text", Summary: "unchanged"})
	other, err := task.Store.NewMainSession()
	if err != nil {
		t.Fatal(err)
	}
	appendActivity(db.Activity{Worker: "mainagent", Kind: "user", Summary: "other", MainSeg: &other.Seq})
	p := sidequestion.Parent{TaskID: taskID, ExplorationID: task.ExpID}
	f.checkpoint(t, p)
	legacyNoa := filepath.Join(f.m.dir, "noa", original)
	if err := os.MkdirAll(legacyNoa, 0o700); err != nil {
		t.Fatal(err)
	}
	rollback := sessionPath(0) + "/rollback" + query
	f.s.chatMu.Lock()
	f.s.chatBusy[task.ID] = true
	f.s.chatMu.Unlock()
	f.call(t, http.MethodPost, rollback, map[string]int64{"turn": second}, http.StatusConflict)
	f.s.chatMu.Lock()
	delete(f.s.chatBusy, task.ID)
	f.s.chatMu.Unlock()
	f.call(t, http.MethodPost, rollback, map[string]int64{"turn": first}, http.StatusConflict)
	f.call(t, http.MethodPost, rollback, map[string]int64{"turn": second}, http.StatusOK)
	if snap, err := f.m.pg.SideSnapshot(t.Context(), p.Key()); err != nil || snap != nil {
		t.Fatalf("removed context survived in side snapshot: %v", err)
	}
	for _, path := range []string{store.MainPath(original), legacyNoa} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("superseded context still on disk: %s: %v", path, err)
		}
	}
	zero := 0
	listMessages := func() []string {
		t.Helper()
		m, err := task.Store.MainSession(&zero)
		if err != nil {
			t.Fatal(err)
		}
		recs, err := store.Load(store.MainPath(agent.MainSessionID(task.ExpID, m)))
		if err != nil {
			t.Fatal(err)
		}
		msgs, _ := transcript.Messages(recs)
		var texts []string
		for _, msg := range msgs {
			texts = append(texts, msg.Content[0].Text)
		}
		return texts
	}
	if texts := listMessages(); !slices.Equal(texts, []string{"first", "reply first"}) {
		t.Fatalf("context after first rollback = %v", texts)
	}
	f.call(t, http.MethodPost, rollback, map[string]int64{"turn": first}, http.StatusOK)
	if texts := listMessages(); len(texts) != 0 {
		t.Fatalf("context after the second rollback = %v", texts)
	}
	f.call(t, http.MethodPost, rollback, map[string]int64{"turn": first}, http.StatusConflict)
	f.call(t, http.MethodDelete, sessionPath(0)+query, nil, http.StatusOK)
	f.call(t, http.MethodPost, chat, map[string]any{"seg": 0, "message": "removed session"}, http.StatusNotFound)
	items, _, err := task.Store.ActivityPage(db.ActivitySessionFilter{}, 0, 100)
	if err != nil || len(items) != 2 || items[0].Summary != "unchanged" || items[1].Summary != "other" {
		t.Fatalf("other sessions changed: %+v, %v", items, err)
	}
	f.call(t, http.MethodDelete, sessionPath(other.Seq)+query, nil, http.StatusOK)
	sessions, err := task.Store.ListMainSessions()
	if err != nil || len(sessions) != 1 || sessions[0].Seq <= other.Seq || sessions[0].LastTurn != 0 {
		t.Fatalf("expected one new empty session, got %+v, %v", sessions, err)
	}
}
