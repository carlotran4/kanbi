package storage

import (
	"context"
	"database/sql"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

func migrateOperatorEvents(ctx context.Context, tx *sql.Tx) error {
	cols, err := tableColumns(ctx, tx, "operator_wakeups")
	if err != nil {
		return err
	}
	if !cols["event_id"] {
		if _, err = tx.ExecContext(ctx, "alter table operator_wakeups add column event_id text"); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, "create unique index if not exists operator_event_id on operator_wakeups(operator_id,event_id) where event_id is not null")
	return err
}

const MaxEventPromptBytes = 4096
const EventWakeReason = "external event"

var eventKey = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,199}$`)
var numericTarget = regexp.MustCompile(`^[0-9]+$`)

type OperatorTriggerResult struct {
	OperatorID int64  `json:"operator_id"`
	WakeID     int64  `json:"wake_id"`
	Status     string `json:"status"`
}

// TriggerOperator only records a wake. The immediate transaction serializes
// name resolution and deduplication with edits, deletion and other submitters.
func (s *Store) TriggerOperator(ctx context.Context, target, key, prompt string) (OperatorTriggerResult, error) {
	var result OperatorTriggerResult
	if !eventKey.MatchString(key) {
		return result, errors.New("invalid --event-id: use 1-200 ASCII identifier characters starting with a letter or digit")
	}
	if len(prompt) > MaxEventPromptBytes || !utf8.ValidString(prompt) || strings.TrimSpace(prompt) == "" || strings.IndexFunc(prompt, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' && r != '\r' }) >= 0 {
		return result, errors.New("event prompt must be nonempty UTF-8 text up to 4096 bytes without terminal controls")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return result, err
	}
	defer tx.Rollback()
	if strings.HasPrefix(target, "operator:") || numericTarget.MatchString(target) {
		id, e := strconv.ParseInt(strings.TrimPrefix(target, "operator:"), 10, 64)
		if e != nil || id <= 0 {
			return result, errors.New("invalid Operator ID")
		}
		err = tx.QueryRowContext(ctx, "select id from operators where id=? and deleted_at is null", id).Scan(&result.OperatorID)
	} else {
		err = tx.QueryRowContext(ctx, "select min(id) from operators where name=? collate nocase and deleted_at is null having count(*)=1", target).Scan(&result.OperatorID)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return result, errors.New("Operator unavailable or ambiguous; use a live Operator ID")
	}
	if err != nil {
		return result, err
	}
	var prior string
	err = tx.QueryRowContext(ctx, "select id,prompt from operator_wakeups where operator_id=? and event_id=?", result.OperatorID, key).Scan(&result.WakeID, &prior)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		now := time.Now().UTC()
		r, e := tx.ExecContext(ctx, "insert into operator_wakeups(operator_id,event_id,reason,prompt,due_at,created_at) values(?,?,?,?,?,?)", result.OperatorID, key, EventWakeReason, prompt, now, now)
		if e != nil {
			return result, e
		}
		result.WakeID, err = r.LastInsertId()
		if err != nil {
			return result, err
		}
		result.Status = "queued"
	case err != nil:
		return result, err
	case prior != prompt:
		return result, errors.New("event ID already used with a different prompt")
	default:
		result.Status = "duplicate"
	}
	return result, tx.Commit()
}
