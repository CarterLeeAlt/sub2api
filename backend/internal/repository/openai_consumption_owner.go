package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/google/uuid"
)

const openAIConsumptionOwnerLockPrefix = "openai-consumption-owner:"

// An owner uses one dedicated database session for overlapping calls. The
// execution deadline expires before its database lease; loss cancels every
// attached upstream. Recovery requires both an expired lease and the free lock.
type openAIConsumptionOwners struct {
	mu      sync.Mutex
	current *openAIConsumptionOwner
	calls   map[string]*openAIConsumptionOwner
}

type openAIConsumptionTerminal struct {
	id, pool, status string
	finished         time.Time
	consumption      *service.OpenAIConsumption
}

type openAIConsumptionOwner struct {
	id        string
	conn      *sql.Conn
	ctx       context.Context
	cancel    context.CancelFunc
	refs      int
	done      chan struct{}
	repo      *usageLogRepository
	mu        sync.Mutex
	terminals map[string]openAIConsumptionTerminal
}

func (r *usageLogRepository) AcquireOpenAIConsumptionOwner(ctx context.Context) (*service.OpenAIConsumptionOwner, error) {
	owners := &r.consumptionOwners
	owners.mu.Lock()
	defer owners.mu.Unlock()
	owner := owners.current
	if owner == nil || owner.ctx.Err() != nil {
		db, ok := r.sql.(*sql.DB)
		if !ok {
			return nil, fmt.Errorf("OpenAI consumption owner requires a database pool")
		}
		conn, err := db.Conn(ctx)
		if err != nil {
			return nil, err
		}
		ownerCtx, cancel := context.WithCancel(context.Background())
		owner = &openAIConsumptionOwner{id: uuid.NewString(), conn: conn, ctx: ownerCtx, cancel: cancel, done: make(chan struct{}), repo: r, terminals: map[string]openAIConsumptionTerminal{}}
		if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(hashtextextended($1,0))`, openAIConsumptionOwnerLockPrefix+owner.id); err != nil {
			cancel()
			discardOpenAIConsumptionOwner(conn)
			return nil, err
		}
		// Arm the local deadline before the SQL round trip. It therefore expires
		// before the server lease even when the request or reply is delayed.
		deadline := time.AfterFunc(20*time.Second, cancel)
		if _, err := conn.ExecContext(ctx, `INSERT INTO openai_consumption_owners(id,lease_until) VALUES($1,clock_timestamp()+interval '30 seconds')`, owner.id); err != nil {
			deadline.Stop()
			cancel()
			discardOpenAIConsumptionOwner(conn)
			return nil, err
		}
		owners.current = owner
		go owner.maintain(deadline)
	}
	owner.refs++
	var once sync.Once
	return &service.OpenAIConsumptionOwner{ID: owner.id, Context: owner.ctx, Release: func() {
		once.Do(func() {
			owners.mu.Lock()
			owner.refs--
			last := owner.refs == 0
			if last {
				if owners.current == owner {
					owners.current = nil
				}
				owner.mu.Lock()
				waiting := len(owner.terminals) > 0
				owner.mu.Unlock()
				if !waiting {
					owner.cancel()
				}
			}
			owners.mu.Unlock()
			if last {
				<-owner.done
			}
		})
	}}, nil
}

func (o *openAIConsumptionOwner) maintain(deadline *time.Timer) {
	defer func() {
		o.repo.consumptionOwners.mu.Lock()
		defer o.repo.consumptionOwners.mu.Unlock()
		for id, owner := range o.repo.consumptionOwners.calls {
			if owner == o {
				delete(o.repo.consumptionOwners.calls, id)
			}
		}
	}()
	defer close(o.done)
	defer discardOpenAIConsumptionOwner(o.conn)
	defer o.cancel()
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-o.ctx.Done():
			return
		case <-ticker.C:
			started := time.Now()
			ctx, cancel := context.WithTimeout(o.ctx, 3*time.Second)
			result, err := o.conn.ExecContext(ctx, `UPDATE openai_consumption_owners SET lease_until=clock_timestamp()+interval '30 seconds' WHERE id=$1 AND lease_until>clock_timestamp()`, o.id)
			cancel()
			if err != nil {
				return
			}
			count, err := result.RowsAffected()
			if err != nil || count != 1 || o.ctx.Err() != nil {
				return
			}
			deadline.Reset(time.Until(started.Add(20 * time.Second)))
			// A settlement lock wait must not destroy the independent liveness
			// session or cancel unrelated active streams. Keep its frozen intent
			// for the next pass; a retired owner can fall back to gap recovery.
			if err := o.flushTerminals(); err != nil {
				slog.Error("openai_consumption_completion_pending", "owner_id", o.id, "error", err)
			}
			o.repo.consumptionOwners.mu.Lock()
			idle := o.refs == 0
			o.repo.consumptionOwners.mu.Unlock()
			if idle {
				return
			}
		}
	}
}

func (o *openAIConsumptionOwner) flushTerminals() error {
	o.mu.Lock()
	items := make([]openAIConsumptionTerminal, 0, len(o.terminals))
	for _, item := range o.terminals {
		items = append(items, item)
	}
	o.mu.Unlock()
	if len(items) == 0 {
		return nil
	}
	ctx, cancel := context.WithTimeout(o.ctx, 3*time.Second)
	defer cancel()
	repo := &usageLogRepository{sql: o.repo.sql}
	for _, item := range items {
		if err := repo.finishOpenAIConsumption(ctx, item.id, item.pool, item.status, item.finished, item.consumption); err != nil {
			return err
		}
		o.mu.Lock()
		delete(o.terminals, item.id)
		o.mu.Unlock()
		o.repo.consumptionOwners.mu.Lock()
		delete(o.repo.consumptionOwners.calls, item.id)
		o.repo.consumptionOwners.mu.Unlock()
	}
	return nil
}

func discardOpenAIConsumptionOwner(conn *sql.Conn) {
	// Session locks must never be returned to the general connection pool.
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}

func (r *usageLogRepository) BeginOwnedOpenAIConsumption(ctx context.Context, id string, accountID int64, member, pool string, started time.Time, owner string) error {
	result, err := r.sql.ExecContext(ctx, `INSERT INTO openai_consumption_invocations(id,account_id,member_identity,pool,started_at,status,owner_id)
	 SELECT $1,$2,$3,$4,$5,'pending',id FROM openai_consumption_owners WHERE id=$6 AND lease_until>clock_timestamp()`, id, accountID, member, pool, started, owner)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return fmt.Errorf("OpenAI consumption owner is no longer active")
	}
	r.consumptionOwners.mu.Lock()
	defer r.consumptionOwners.mu.Unlock()
	if r.consumptionOwners.current == nil || r.consumptionOwners.current.id != owner || r.consumptionOwners.current.ctx.Err() != nil {
		return fmt.Errorf("OpenAI consumption owner lost during registration")
	}
	if r.consumptionOwners.calls == nil {
		r.consumptionOwners.calls = map[string]*openAIConsumptionOwner{}
	}
	r.consumptionOwners.calls[id] = r.consumptionOwners.current
	return nil
}

func recoverUnownedOpenAIConsumption(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT i.id,i.member_identity,i.owner_id,(i.status='awaiting' AND i.finished_at IS NOT NULL) FROM openai_consumption_invocations i
	 LEFT JOIN openai_consumption_owners o ON o.id=i.owner_id
	 WHERE i.status IN ('pending','awaiting') AND i.consumption IS NULL
	 AND ((i.status='awaiting' AND i.finished_at IS NOT NULL)
	 OR (i.owner_id IS NOT NULL AND o.lease_until<clock_timestamp()))
	 ORDER BY i.started_at,i.id LIMIT 100`)
	if err != nil {
		return err
	}
	type candidate struct {
		id, member string
		owner      sql.NullString
		finished   bool
	}
	var candidates []candidate
	for rows.Next() {
		var item candidate
		if err := rows.Scan(&item.id, &item.member, &item.owner, &item.finished); err != nil {
			_ = rows.Close()
			return err
		}
		candidates = append(candidates, item)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	for _, item := range candidates {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		err = func() error {
			defer func() { _ = tx.Rollback() }()
			if err := lockOpenAIConsumptionMember(ctx, tx, item.member); err != nil {
				return err
			}
			if item.owner.Valid && !item.finished {
				var locked bool
				if err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(hashtextextended($1,0))`, openAIConsumptionOwnerLockPrefix+item.owner.String).Scan(&locked); err != nil {
					return err
				}
				if !locked {
					return nil
				}
			}
			// Recovery time is a conservative upper boundary, never a guessed
			// upstream completion time. Keep every unknown as a counted gap.
			_, err := tx.ExecContext(ctx, `UPDATE openai_consumption_invocations i SET status='pending',finished_at=COALESCE(finished_at,clock_timestamp())
			 WHERE id=$1 AND status IN ('pending','awaiting') AND consumption IS NULL
			 AND ((status='awaiting' AND finished_at IS NOT NULL)
			 OR (owner_id IS NOT NULL AND EXISTS(SELECT 1 FROM openai_consumption_owners o WHERE o.id=i.owner_id AND o.lease_until<clock_timestamp())))`, item.id)
			if err != nil {
				return err
			}
			var finished time.Time
			if err := tx.QueryRowContext(ctx, `SELECT finished_at FROM openai_consumption_invocations WHERE id=$1 AND status='pending' AND finished_at IS NOT NULL FOR UPDATE`, item.id).Scan(&finished); err != nil {
				if err == sql.ErrNoRows {
					return nil
				}
				return err
			}
			repo := &usageLogRepository{sql: tx}
			if err := repo.FinishOpenAIConsumption(ctx, item.id, "all", "unmetered", finished, nil); err != nil {
				return err
			}
			return tx.Commit()
		}()
		if err != nil {
			return err
		}
	}
	return nil
}

func pruneOpenAIConsumptionOwnerBatch(ctx context.Context, db *sql.DB) (int64, error) {
	result, err := db.ExecContext(ctx, `WITH candidates AS MATERIALIZED (
	 SELECT id FROM openai_consumption_owners o WHERE lease_until<clock_timestamp()
	 AND NOT EXISTS(SELECT 1 FROM openai_consumption_invocations i WHERE i.owner_id=o.id AND (i.status IN ('pending','awaiting') OR (i.status='unmetered' AND i.consumption IS NOT NULL)))
	 ORDER BY lease_until,id LIMIT 1000
	), unlocked AS MATERIALIZED (
	 SELECT id FROM candidates WHERE pg_try_advisory_xact_lock(hashtextextended($1||id,0))
	) DELETE FROM openai_consumption_owners o USING unlocked u WHERE o.id=u.id AND o.lease_until<clock_timestamp()
	 AND NOT EXISTS(SELECT 1 FROM openai_consumption_invocations i WHERE i.owner_id=o.id AND (i.status IN ('pending','awaiting') OR (i.status='unmetered' AND i.consumption IS NOT NULL)))`, openAIConsumptionOwnerLockPrefix)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}
