package toolrunner

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"

	"elida/internal/a2a"
	"elida/internal/toolauth"
)

const (
	maxStreamBytes  = 64 << 10
	maxStreamEvents = 64
)

type sseLines struct {
	reader  *bufio.Reader
	line    []byte
	total   int
	afterCR bool
}

// A CR ends the line immediately. Consume an optional LF on the next read
// so a CR-only peer need not send another byte before we process the event.
func (s *sseLines) next() ([]byte, error) {
	s.line = s.line[:0]
	for {
		b, err := s.reader.ReadByte()
		if err != nil {
			if err == io.EOF && len(s.line) != 0 {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
		s.total++
		if s.total > maxStreamBytes {
			return nil, ErrA2AUnknown
		}
		if s.afterCR && b == '\n' {
			s.afterCR = false
			continue
		}
		s.afterCR = b == '\r'
		if s.afterCR || b == '\n' {
			return s.line, nil
		}
		s.line = append(s.line, b)
	}
}

// Read only complete SSE events. EOF cannot terminate a partial frame.
// Never reconnect or resubmit a message to recover a missing observation.
func catalogStream(ctx context.Context, body io.Reader, binding, id string, record func(remoteTask, uint32) error) (catalogResult, error) {
	lines := sseLines{reader: bufio.NewReader(io.LimitReader(body, maxStreamBytes+1))}
	var data []byte
	var first catalogResult
	var events int
	var number uint32
	for {
		line, err := lines.next()
		if err == io.EOF && len(data) == 0 && first.status != "" && ctx.Err() == nil {
			return first, nil
		}
		if err != nil || ctx.Err() != nil {
			return catalogResult{}, ErrA2AUnknown
		}
		if len(line) != 0 {
			field, value, _ := bytes.Cut(line, []byte(":"))
			switch string(field) {
			case "", "id", "event", "retry":
				continue
			case "data":
			default:
				return catalogResult{}, ErrA2AUnknown
			}
			value = bytes.TrimPrefix(value, []byte(" "))
			if len(data)+len(value) > toolauth.MaxBody {
				return catalogResult{}, ErrA2AUnknown
			}
			data = append(data, value...)
			data = append(data, '\n')
			continue
		}
		if len(data) == 0 {
			continue
		}
		events++
		frame, err := decodeEnvelope(data, binding, id)
		data = data[:0]
		if err != nil || events > maxStreamEvents {
			return catalogResult{}, ErrA2AUnknown
		}
		if events == 1 {
			first, err = frame.initial()
			if err != nil {
				return catalogResult{}, err
			}
			if first.task == nil {
				continue
			}
		} else {
			if first.task == nil {
				return catalogResult{}, ErrA2AUnknown
			}
			next, updateErr := frame.nextTask(*first.task)
			if updateErr != nil {
				return catalogResult{}, updateErr
			}
			if next == *first.task {
				continue
			}
			first.task = &next
		}
		number++
		if err = record(*first.task, number); err != nil {
			return catalogResult{}, err
		}
		if first.task.stopsStream() {
			return catalogResult{}, ErrA2ATaskObserved
		}
	}
}

func (t remoteTask) stopsStream() bool {
	return t.state.Terminal() || t.state == "TASK_STATE_INPUT_REQUIRED" || t.state == "TASK_STATE_AUTH_REQUIRED"
}

func (t remoteTask) accepts(id, contextID string) bool {
	return id == t.id && a2a.ValidRemoteID(contextID) && (t.contextID == "" || t.contextID == contextID)
}

func (frame responseEnvelope) nextTask(last remoteTask) (remoteTask, error) {
	if frame.Task != nil {
		task, err := parseTask(frame.Task)
		if err != nil || task.id != last.id || last.contextID != "" && task.contextID != last.contextID {
			return remoteTask{}, ErrA2AUnknown
		}
		if *task != last && !task.stopsStream() {
			return remoteTask{}, ErrA2AUnknown
		}
		return *task, nil
	}
	if frame.Artifact != nil {
		// Validate the binding, then discard the artifact without sending
		// any of its content to the worker or the private socket.
		var v struct {
			TaskID    string         `json:"taskId"`
			ContextID string         `json:"contextId"`
			Artifact  jsontext.Value `json:"artifact"`
			Append    bool           `json:"append"`
			LastChunk bool           `json:"lastChunk"`
			Metadata  jsontext.Value `json:"metadata"`
		}
		if json.Unmarshal(frame.Artifact, &v, json.RejectUnknownMembers(true)) != nil || v.Artifact.Kind() != '{' || !last.accepts(v.TaskID, v.ContextID) {
			return remoteTask{}, ErrA2AUnknown
		}
		last.contextID = v.ContextID
		return last, nil
	}
	var update struct {
		TaskID    string         `json:"taskId"`
		ContextID string         `json:"contextId"`
		Status    remoteStatus   `json:"status"`
		Metadata  jsontext.Value `json:"metadata"`
	}
	if json.Unmarshal(frame.Status, &update, json.RejectUnknownMembers(true)) != nil || !last.accepts(update.TaskID, update.ContextID) {
		return remoteTask{}, ErrA2AUnknown
	}
	if !update.Status.State.Valid() || update.Status.State == a2a.Submitted && last.state != a2a.Submitted {
		return remoteTask{}, ErrA2AUnknown
	}
	return remoteTask{id: update.TaskID, contextID: update.ContextID, state: update.Status.State}, nil
}
