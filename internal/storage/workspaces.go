package storage

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

const workspaceSelectSQL = `select id,ticket_id,board_id,kind,state,is_current,owns_worktree,repository_root,common_dir,worktree_path,launch_subdir,launch_cwd,branch_name,source_branch,source_commit_sha,base_commit_sha,last_status_json,last_error,integrated_at,retired_at,created_at,updated_at from ticket_workspaces`

type workspaceScanner interface {
	Scan(dest ...any) error
}

func scanWorkspace(row workspaceScanner, w *Workspace) error {
	var isCurrent, owns int
	if err := row.Scan(
		&w.ID, &w.TicketID, &w.BoardID, &w.Kind, &w.State, &isCurrent, &owns,
		&w.RepositoryRoot, &w.CommonDir, &w.WorktreePath, &w.LaunchSubdir, &w.LaunchCWD,
		&w.BranchName, &w.SourceBranch, &w.SourceCommitSHA, &w.BaseCommitSHA,
		&w.LastStatusJSON, &w.LastError, &w.IntegratedAt, &w.RetiredAt, &w.CreatedAt, &w.UpdatedAt,
	); err != nil {
		return err
	}
	w.IsCurrent = isCurrent == 1
	w.OwnsWorktree = owns == 1
	return nil
}

// CurrentWorkspace returns the current workspace for a ticket. Integrated
// workspaces remain current while their filesystem checkout is retired so they
// can be rehydrated at the same launch path.
func (s *Store) CurrentWorkspace(ctx context.Context, ticketID int64) (Workspace, bool, error) {
	var w Workspace
	err := scanWorkspace(s.db.QueryRowContext(ctx, workspaceSelectSQL+` where ticket_id=? and is_current=1 order by id desc limit 1`, ticketID), &w)
	if errors.Is(err, sql.ErrNoRows) {
		return Workspace{}, false, nil
	}
	if err != nil {
		return Workspace{}, false, err
	}
	return w, true, nil
}

// WorkspaceByID returns a workspace by primary key.
func (s *Store) WorkspaceByID(ctx context.Context, id int64) (Workspace, bool, error) {
	var w Workspace
	err := scanWorkspace(s.db.QueryRowContext(ctx, workspaceSelectSQL+` where id=?`, id), &w)
	if errors.Is(err, sql.ErrNoRows) {
		return Workspace{}, false, nil
	}
	if err != nil {
		return Workspace{}, false, err
	}
	return w, true, nil
}

// ListCurrentWorkspaces returns all current workspaces, optionally filtered by board.
func (s *Store) ListCurrentWorkspaces(ctx context.Context, boardID int64) ([]Workspace, error) {
	query := workspaceSelectSQL + ` where is_current=1`
	var args []any
	if boardID > 0 {
		query += ` and board_id=?`
		args = append(args, boardID)
	}
	query += ` order by id`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Workspace
	for rows.Next() {
		var w Workspace
		if err := scanWorkspace(rows, &w); err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

// CreateWorkspaceClaims inserts a new current workspace and retires any previous current claim.
// The caller is responsible for provisioning the filesystem/Git resource and advancing state.
func (s *Store) CreateWorkspaceClaim(ctx context.Context, w Workspace) (int64, error) {
	if w.TicketID == 0 || w.BoardID == 0 {
		return 0, errors.New("workspace requires ticket and board")
	}
	if strings.TrimSpace(w.Kind) == "" {
		w.Kind = WorkspaceKindGitWorktree
	}
	if strings.TrimSpace(w.State) == "" {
		w.State = WorkspaceStateProvisioning
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()

	// Serialize with board lifecycle through the board row.
	if _, err := tx.ExecContext(ctx, `update boards set updated_at=updated_at where id=?`, w.BoardID); err != nil {
		return 0, err
	}
	now := time.Now().UTC()
	var current int
	if err := tx.QueryRowContext(ctx, `select count(*) from ticket_workspaces where ticket_id=? and is_current=1`, w.TicketID).Scan(&current); err != nil {
		return 0, err
	}
	if current > 0 {
		return 0, errors.New("ticket already has a current workspace")
	}
	owns := 0
	if w.OwnsWorktree {
		owns = 1
	}
	res, err := tx.ExecContext(ctx, `insert into ticket_workspaces(
ticket_id,board_id,kind,state,is_current,owns_worktree,repository_root,common_dir,worktree_path,launch_subdir,launch_cwd,branch_name,source_branch,source_commit_sha,base_commit_sha,last_status_json,last_error,created_at,updated_at
) values(?,?,?,?,1,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		w.TicketID, w.BoardID, w.Kind, w.State, owns,
		w.RepositoryRoot, w.CommonDir, w.WorktreePath, w.LaunchSubdir, w.LaunchCWD,
		w.BranchName, w.SourceBranch, w.SourceCommitSHA, w.BaseCommitSHA,
		nullStringValue(w.LastStatusJSON), nullStringValue(w.LastError), now, now)
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique constraint failed") {
			return 0, errors.New("ticket already has a current workspace")
		}
		return 0, err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, err
	}
	return id, tx.Commit()
}

// UpdateWorkspace replaces mutable workspace fields for an existing row.
func (s *Store) UpdateWorkspace(ctx context.Context, w Workspace) error {
	if w.ID == 0 {
		return errors.New("workspace id is required")
	}
	owns := 0
	if w.OwnsWorktree {
		owns = 1
	}
	current := 0
	if w.IsCurrent {
		current = 1
	}
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx, `update ticket_workspaces set
kind=?,state=?,is_current=?,owns_worktree=?,repository_root=?,common_dir=?,worktree_path=?,launch_subdir=?,launch_cwd=?,
branch_name=?,source_branch=?,source_commit_sha=?,base_commit_sha=?,last_status_json=?,last_error=?,
integrated_at=?,retired_at=?,updated_at=?
where id=?`,
		w.Kind, w.State, current, owns, w.RepositoryRoot, w.CommonDir, w.WorktreePath, w.LaunchSubdir, w.LaunchCWD,
		w.BranchName, w.SourceBranch, w.SourceCommitSHA, w.BaseCommitSHA, nullStringValue(w.LastStatusJSON), nullStringValue(w.LastError),
		nullTimeValue(w.IntegratedAt), nullTimeValue(w.RetiredAt), now, w.ID)
	return requireAffected(res, err)
}

// MarkWorkspaceState sets lifecycle state and optional diagnostic error text.
func (s *Store) MarkWorkspaceState(ctx context.Context, id int64, state, lastError string) error {
	if strings.TrimSpace(state) == "" {
		return errors.New("workspace state is required")
	}
	now := time.Now().UTC()
	var errText any
	if strings.TrimSpace(lastError) != "" {
		errText = lastError
	} else {
		errText = nil
	}
	res, err := s.db.ExecContext(ctx, `update ticket_workspaces set state=?, last_error=?, updated_at=? where id=?`, state, errText, now, id)
	return requireAffected(res, err)
}

// SaveWorkspaceStatusJSON stores the latest observed git status projection.
func (s *Store) SaveWorkspaceStatusJSON(ctx context.Context, id int64, statusJSON string) error {
	value := nullableString(statusJSON)
	res, err := s.db.ExecContext(ctx, `update ticket_workspaces set last_status_json=?, last_error=null, updated_at=? where id=? and (last_status_json is not ? or last_error is not null)`, value, time.Now().UTC(), id, value)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil || n > 0 {
		return err
	}
	// Preserve missing-row errors while treating an unchanged observation as a
	// successful no-op. updated_at records a changed projection, not a heartbeat.
	var existing int64
	return s.reader().QueryRowContext(ctx, `select id from ticket_workspaces where id=?`, id).Scan(&existing)
}

// RecordWorkspaceObservationError preserves workspace lifecycle state while
// surfacing a stale/unavailable Git observation separately from session state.
func (s *Store) RecordWorkspaceObservationError(ctx context.Context, id int64, reason string) error {
	res, err := s.db.ExecContext(ctx, `update ticket_workspaces set last_error=?, updated_at=? where id=?`, nullableString(reason), time.Now().UTC(), id)
	return requireAffected(res, err)
}

// MarkWorkspaceIntegrated records a successful integration while retaining the
// workspace as current. retired_at means only the linked checkout was retired;
// its branch and durable identity remain available for rehydration.
func (s *Store) MarkWorkspaceIntegrated(ctx context.Context, id int64) error {
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx, `update ticket_workspaces set state=?, is_current=1, integrated_at=?, retired_at=?, last_error=null, updated_at=? where id=?`,
		WorkspaceStateIntegrated, now, now, now, id)
	return requireAffected(res, err)
}

// MarkWorkspaceRehydrated records that the retained branch is checked out again.
func (s *Store) MarkWorkspaceRehydrated(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `update ticket_workspaces set state=?, is_current=1, retired_at=null, last_error=null, updated_at=? where id=?`,
		WorkspaceStateReady, time.Now().UTC(), id)
	return requireAffected(res, err)
}

// MarkWorkspaceCleanupRequired records that integration succeeded but retiring
// the filesystem checkout still needs repair. The branch is never deleted.
func (s *Store) MarkWorkspaceCleanupRequired(ctx context.Context, id int64, reason string) error {
	now := time.Now().UTC()
	res, err := s.db.ExecContext(ctx, `update ticket_workspaces set state=?, is_current=1, integrated_at=coalesce(integrated_at,?), last_error=?, updated_at=? where id=?`,
		WorkspaceStateCleanupReq, now, nullableString(reason), now, id)
	return requireAffected(res, err)
}

// ClearCurrentWorkspace unsets the current flag without deleting history.
func (s *Store) ClearCurrentWorkspace(ctx context.Context, ticketID int64) error {
	_, err := s.db.ExecContext(ctx, `update ticket_workspaces set is_current=0, updated_at=? where ticket_id=? and is_current=1`, time.Now().UTC(), ticketID)
	return err
}

// RepairWorkspace commits only the validated snapshot. Adoption additionally
// requires an idle ticket and exclusive ownership of the destination branch.
func (s *Store) RepairWorkspace(ctx context.Context, w Workspace, branch string) error {
	if branch == "" || w.State != WorkspaceStateRepairNeeded || !w.IsCurrent || !w.OwnsWorktree || w.Kind != WorkspaceKindGitWorktree {
		return errors.New("workspace is not repairable")
	}
	res, err := s.db.ExecContext(ctx, `update ticket_workspaces set branch_name=?,state='ready',last_error=null,last_status_json=null,updated_at=?
 where id=? and ticket_id=? and board_id=? and kind=? and is_current=1 and owns_worktree=1 and retired_at is null and state='repair_needed'
 and branch_name=? and repository_root=? and common_dir=? and worktree_path=? and launch_subdir=? and launch_cwd=?
 and exists(select 1 from tickets t where t.id=? and t.board_id=? and t.archived_at is null)
 and not exists(select 1 from ticket_workspaces other where other.id<>? and other.is_current=1 and other.common_dir=? and other.branch_name=?)
 and (?=branch_name or not exists(select 1 from sessions where ticket_id=? and is_active=1))`,
		branch, time.Now().UTC(), w.ID, w.TicketID, w.BoardID, w.Kind, w.BranchName, w.RepositoryRoot, w.CommonDir, w.WorktreePath, w.LaunchSubdir, w.LaunchCWD, w.TicketID, w.BoardID, w.ID, w.CommonDir, branch, branch, w.TicketID)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return errors.New("workspace changed, branch already owned, or ticket session active")
	}
	return nil
}

// RecordWorkspaceMismatch never demotes a retired or concurrently changed record.
func (s *Store) RecordWorkspaceMismatch(ctx context.Context, w Workspace, reason string) error {
	_, err := s.db.ExecContext(ctx, `update ticket_workspaces set state='repair_needed',last_error=?,updated_at=?
 where id=? and ticket_id=? and board_id=? and is_current=1 and owns_worktree=1 and retired_at is null
 and branch_name=? and state=? and state in ('ready','resolving','repair_needed') and (state!='repair_needed' or last_error is not ?)`, reason, time.Now().UTC(), w.ID, w.TicketID, w.BoardID, w.BranchName, w.State, reason)
	return err
}
