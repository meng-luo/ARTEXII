package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sidequestion"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/transcript"
)

type mainTurnCheckpoint struct {
	Offset *int64 `json:"main_transcript_offset,omitempty"`
}

var errMainCheckpoint = errors.New("无法确认该轮对话的上下文边界")

func writeMainSessionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrMainSessionNotFound):
		writeErr(w, 404, err.Error())
	case errors.Is(err, db.ErrMainTurnNotFound), errors.Is(err, db.ErrMainTurnChanged), errors.Is(err, errMainCheckpoint):
		writeErr(w, 409, err.Error())
	default:
		writeErr(w, 500, err.Error())
	}
}

func (s *Server) deleteMainSession(w http.ResponseWriter, r *http.Request) {
	s.editMainSession(w, r, true, 0)
}

func (s *Server) rollbackMainSession(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Turn int64 `json:"turn"`
	}
	if err := decode(r, &in); err != nil || in.Turn <= 0 {
		writeErr(w, 400, "缺少有效的对话轮次")
		return
	}
	s.editMainSession(w, r, false, in.Turn)
}

func (s *Server) editMainSession(w http.ResponseWriter, r *http.Request, deleting bool, expectedTurn int64) {
	t := s.m.ResolveTask(r.URL.Query().Get("task"))
	if t == nil {
		writeErr(w, 404, "task not found")
		return
	}
	seq64, err := strconv.ParseInt(r.PathValue("seq"), 10, 32)
	if err != nil || seq64 < 0 {
		writeErr(w, 400, "无效的主 Agent 会话")
		return
	}
	seq := int(seq64)
	s.chatMu.Lock()
	if s.engine.IsDeleting(t.ID) || s.chatBusy[t.ID] {
		s.chatMu.Unlock()
		writeErr(w, 409, "任务或主 Agent 忙碌，请稍候")
		return
	}
	s.chatBusy[t.ID] = true
	s.chatMu.Unlock()
	defer s.finishTaskChat(t.ID, func(error) {})

	previous, err := t.Store.MainSession(&seq)
	if err != nil {
		writeMainSessionError(w, err)
		return
	}
	taskID, _ := strconv.ParseInt(t.ID, 10, 64)
	sideKey := (sidequestion.Parent{TaskID: taskID, ExplorationID: t.ExpID}).Key()
	if s.side != nil {
		s.side.commands.Lock()
		defer s.side.commands.Unlock()
	}
	// Keep the existing context selected until its replacement and the activity
	// deletion are committed together. The archived task uses the same revision.
	ctx, cancel := context.WithTimeout(s.ctx, 30*time.Second)
	defer cancel()
	change, err := t.Store.EditMainSession(ctx, seq, deleting, expectedTurn, sideKey, func(m db.MainSession, turn db.MainTurn) error {
		return stageMainRollback(s.m.dir, t.ExpID, m, turn)
	})
	if err != nil {
		writeMainSessionError(w, err)
		return
	}
	if s.side != nil {
		s.side.mu.Lock()
		delete(s.side.pending, sideKey)
		delete(s.side.latest, sideKey)
		for _, run := range s.side.runs {
			if run.key == sideKey {
				run.cancel()
			}
		}
		s.side.mu.Unlock()
	}
	discardMainContext(s.m.dir, agent.MainSessionID(t.ExpID, previous))
	writeJSON(w, 200, change)
}

func mainTranscriptSize(dir, id string) (int64, error) {
	stat, err := os.Stat(transcript.NewStore(filepath.Join(dir, "transcripts")).MainPath(id))
	if errors.Is(err, os.ErrNotExist) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return stat.Size(), nil
}

func discardMainContext(dir, id string) {
	root := filepath.Join(dir, "transcripts")
	for _, path := range []string{
		transcript.NewStore(root).MainPath(id), filepath.Join(root, id), filepath.Join(dir, "noa", id),
	} {
		if err := os.RemoveAll(path); err != nil {
			log.Printf("[main session] remove superseded context %s: %v", id, err)
		}
	}
}

func stageMainRollback(dir string, expID int64, session db.MainSession, turn db.MainTurn) error {
	root := filepath.Join(dir, "transcripts")
	store := transcript.NewStore(root)
	src, err := os.Open(store.MainPath(agent.MainSessionID(expID, session)))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if src != nil {
		defer src.Close()
	}
	var checkpoint mainTurnCheckpoint
	if len(turn.Metadata) > 0 {
		if err := json.Unmarshal(turn.Metadata, &checkpoint); err != nil {
			return err
		}
	}
	var offset int64
	if checkpoint.Offset != nil {
		offset = *checkpoint.Offset
	} else if src != nil {
		offset, err = legacyMainTurnOffset(src, turn)
		if err != nil {
			return err
		}
		if _, err := src.Seek(0, io.SeekStart); err != nil {
			return err
		}
	}
	session.ContextRevision++
	dest := store.MainPath(agent.MainSessionID(expID, session))
	if offset == 0 {
		// A previous, uncommitted attempt may have staged this revision.
		if err := os.Remove(dest); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	if offset < 0 || src == nil {
		return errMainCheckpoint
	}
	file, err := os.CreateTemp(root, ".main-rollback-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, copyErr := io.CopyN(file, src, offset)
	syncErr := file.Sync()
	if err := errors.Join(copyErr, syncErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), dest)
}

// Legacy turns have no byte checkpoint. Match the first persisted user prompt
// after its activity row, not a duplicate of that prompt emitted by compaction.
func legacyMainTurnOffset(src io.Reader, turn db.MainTurn) (int64, error) {
	lines := bufio.NewReader(src)
	var offset int64
	for {
		line, err := lines.ReadBytes('\n')
		if errors.Is(err, io.EOF) && len(line) == 0 {
			return offset, nil // a legacy rule-mode turn has no model messages
		}
		if err != nil {
			return 0, errMainCheckpoint
		}
		var rec transcript.Record
		if err := json.Unmarshal(line, &rec); err != nil {
			return 0, errMainCheckpoint
		}
		at, err := time.Parse(time.RFC3339Nano, rec.Timestamp)
		if err != nil {
			return 0, errMainCheckpoint
		}
		if !at.Before(turn.CreatedAt) {
			msg := rec.Message
			if msg != nil && msg.Role == llm.RoleUser && len(msg.Content) == 1 {
				text := msg.Content[0].Text
				if text == turn.Summary ||
					strings.HasPrefix(text, turn.Summary+"\n\n【用户引用的记录快照】") ||
					strings.HasPrefix(text, turn.Summary+"\n\n【用户上传的附件】") {
					return offset, nil
				}
			}
			return 0, fmt.Errorf("%w：旧会话缺少可靠的轮次记录", errMainCheckpoint)
		}
		offset += int64(len(line))
	}
}
