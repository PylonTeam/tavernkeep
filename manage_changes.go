package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
)

type changeRequest struct {
	actor, requestID, reason string
	fingerprint              [32]byte
}

type manageEvent struct {
	ID         string          `json:"id"`
	At         int64           `json:"at"`
	Actor      string          `json:"actor"`
	Action     string          `json:"action"`
	Target     string          `json:"target"`
	TargetName string          `json:"targetName,omitempty"`
	Before     json.RawMessage `json:"before,omitempty"`
	After      json.RawMessage `json:"after,omitempty"`
	Reason     string          `json:"reason,omitempty"`
	Result     string          `json:"result,omitempty"`
}

var (
	changeID        = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	errChangeReused = errors.New("request already used")
	errChangeStale  = errors.New("value changed")
)

// Decode each required field exactly once. DisallowUnknownFields alone still
// accepts duplicate keys, case variants and null in place of a number.
func decodeChange(payload string, fields map[string]any) bool {
	dec := json.NewDecoder(strings.NewReader(payload))
	if start, err := dec.Token(); err != nil || start != json.Delim('{') || !utf8.ValidString(payload) {
		return false
	}
	seen := make(map[string]bool)
	for dec.More() {
		key, err := dec.Token()
		name, ok := key.(string)
		value := fields[name]
		if err != nil || !ok || value == nil || seen[name] || dec.Decode(&value) != nil || value == nil {
			return false
		}
		seen[name] = true
	}
	end, err := dec.Token()
	return err == nil && end == json.Delim('}') && len(seen) == len(fields) && dec.Decode(new(any)) == io.EOF
}

func readChange(c *gin.Context, fields map[string]any) *changeRequest {
	if c.ContentType() != "application/x-www-form-urlencoded" {
		manageError(c, http.StatusUnsupportedMediaType, "Expected a form.")
		return nil
	}
	req := c.Request
	req.Body = http.MaxBytesReader(c.Writer, req.Body, 16<<10)
	change := &changeRequest{actor: c.GetString("webAdmin")}
	var expectedActor string
	fields["actor"], fields["requestId"], fields["reason"] = &expectedActor, &change.requestID, &change.reason
	if req.URL.RawQuery != "" || req.ParseForm() != nil || len(req.PostForm) != 1 || len(req.PostForm["payload"]) != 1 ||
		!decodeChange(req.PostForm.Get("payload"), fields) || !changeID.MatchString(change.requestID) ||
		utf8.RuneCountInString(change.reason) > 160 || strings.IndexFunc(change.reason, unicode.IsControl) >= 0 {
		manageError(c, http.StatusBadRequest, "Invalid change.")
		return nil
	}
	if change.actor == "" || expectedActor != change.actor {
		manageError(c, http.StatusForbidden, "Account changed. Sign in again.")
		return nil
	}
	// Hash the typed values so JSON member order and spacing are immaterial.
	data, err := json.Marshal(fields)
	if err != nil {
		manageError(c, http.StatusBadRequest, "Invalid change.")
		return nil
	}
	change.fingerprint = sha256.Sum256(data)
	change.reason = strings.TrimSpace(change.reason)
	return change
}

// An editor returns only the edited values for the receipt. A stale edit
// returns the current values in before, without writing anything.
type changeEdit func(*sql.Tx) (before, after any, err error)

func (m manager) save(c *gin.Context, req *changeRequest, action, target string, edit changeEdit) {
	event, err := m.commitChange(c.Request.Context(), req, action, target, edit)
	switch {
	case errors.Is(err, errChangeReused):
		manageError(c, http.StatusConflict, "Request ID already used for a different change.")
	case errors.Is(err, errChangeStale):
		c.JSON(http.StatusConflict, gin.H{"error": "Record changed.", "current": event.Before})
	case errors.Is(err, sql.ErrNoRows):
		manageError(c, http.StatusNotFound, "Record not found.")
	case err != nil:
		c.Error(err)
		manageError(c, http.StatusInternalServerError, "Could not save change.")
	default:
		c.JSON(http.StatusOK, event)
	}
}

func (m manager) commitChange(ctx context.Context, req *changeRequest, action, target string, edit changeEdit) (manageEvent, error) {
	event := manageEvent{Actor: req.actor}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return event, err
	}
	defer tx.Rollback()

	var fingerprint, previous, next []byte
	err = tx.QueryRowContext(ctx, `SELECT 'change-' || id, at, action, target, fingerprint, before_json, after_json, reason
		FROM admin_change WHERE actor=? AND request_id=?`, req.actor, req.requestID).
		Scan(&event.ID, &event.At, &event.Action, &event.Target, &fingerprint, &previous, &next, &event.Reason)
	if err == nil {
		if event.Action != action || event.Target != target || !bytes.Equal(fingerprint, req.fingerprint[:]) {
			return event, errChangeReused
		}
		event.Before, event.After = previous, next
		return event, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return event, err
	}

	before, after, editErr := edit(tx)
	if editErr != nil && !errors.Is(editErr, errChangeStale) {
		return event, editErr
	}
	event.Before, err = json.Marshal(before)
	if err != nil {
		return event, err
	}
	if editErr != nil {
		return event, editErr
	}
	event.After, err = json.Marshal(after)
	if err != nil {
		return event, err
	}
	event.At, event.Action, event.Target, event.Reason = time.Now().UnixMilli(), action, target, req.reason
	err = tx.QueryRowContext(ctx, `INSERT INTO admin_change
		(at, actor, action, target, request_id, fingerprint, before_json, after_json, reason)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) RETURNING 'change-' || id`,
		event.At, event.Actor, action, target, req.requestID, req.fingerprint[:],
		string(event.Before), string(event.After), req.reason).Scan(&event.ID)
	if err != nil {
		return event, err
	}
	return event, tx.Commit()
}

// Each source has independent IDs. Include all three sort keys so rows with
// identical timestamps and IDs survive pagination without gaps or repeats.
func (m manager) activity(c *gin.Context) {
	q, limit := managePage(c, "actor", "target", "action")
	if q == nil {
		return
	}
	at, source, id := int64(math.MaxInt64), 1, int64(math.MaxInt64)
	if cursor := q.Get("cursor"); cursor != "" {
		_, err := fmt.Sscanf(cursor, "%d:%d:%d", &at, &source, &id)
		if err != nil || at < 0 || source < 0 || source > 1 || id < 1 || fmt.Sprintf("%d:%d:%d", at, source, id) != cursor {
			manageError(c, http.StatusBadRequest, "Invalid cursor.")
			return
		}
	}
	rows, err := m.db.QueryContext(c.Request.Context(), `WITH activity AS (
		SELECT 1 AS source, id, at, actor, action, target, before_json, after_json, reason, '' AS result,
			coalesce((SELECT name FROM match_player WHERE id=target AND action='Gems' ORDER BY match_id DESC LIMIT 1),'') AS target_name
			FROM admin_change
		UNION ALL
		SELECT 0, id, at, actor, action, target, '', '', '',
			CASE WHEN result='accepted' THEN 'accepted' ELSE 'failed' END, ''
			FROM admin_events
	)
	SELECT source, id, at, actor, action, target, before_json, after_json, reason, result, target_name
	FROM activity WHERE (at, source, id) < (?1, ?2, ?3) AND (?4='' OR actor=?4)
		AND (?5='' OR target=?5) AND (?6='' OR action=?6)
		AND (?7='' OR instr(lower(actor || ' ' || target || ' ' || action || ' ' || target_name), lower(?7)))
	ORDER BY at DESC, source DESC, id DESC LIMIT ?8`,
		at, source, id, q.Get("actor"), q.Get("target"), q.Get("action"), q.Get("q"), limit+1)
	if err != nil {
		manageDatabaseError(c, err)
		return
	}
	defer rows.Close()
	events := make([]manageEvent, 0, limit)
	nextCursor := ""
	for rows.Next() {
		if len(events) == limit {
			nextCursor = fmt.Sprintf("%d:%d:%d", events[limit-1].At, source, id)
			continue
		}
		var event manageEvent
		var previous, next []byte
		if err := rows.Scan(&source, &id, &event.At, &event.Actor, &event.Action, &event.Target,
			&previous, &next, &event.Reason, &event.Result, &event.TargetName); err != nil {
			manageDatabaseError(c, err)
			return
		}
		event.ID = fmt.Sprintf("event-%d", id)
		if source == 1 {
			event.ID = fmt.Sprintf("change-%d", id)
			event.Before, event.After = previous, next
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		manageDatabaseError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"events": events, "nextCursor": nextCursor})
}
