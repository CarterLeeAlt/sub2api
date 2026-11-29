//go:build unit

package repository

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/service"
	"github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// Fault injection wraps only Commit: all statements and the actual commit run
// against PostgreSQL, then the caller loses the successful acknowledgement.
type consumptionLostAckConnector struct {
	driver.Connector
	lose atomic.Bool
}

func (c *consumptionLostAckConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.Connector.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &consumptionLostAckConn{Conn: conn, lose: &c.lose}, nil
}

type consumptionLostAckConn struct {
	driver.Conn
	lose *atomic.Bool
}

func (c *consumptionLostAckConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *consumptionLostAckConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	conn, ok := c.Conn.(driver.ConnBeginTx)
	if !ok {
		return nil, errors.New("PostgreSQL connection does not support BeginTx")
	}
	tx, err := conn.BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &consumptionLostAckTx{Tx: tx, lose: c.lose}, nil
}

type consumptionLostAckTx struct {
	driver.Tx
	lose *atomic.Bool
}

func (tx *consumptionLostAckTx) Commit() error {
	if err := tx.Tx.Commit(); err != nil {
		return err
	}
	if tx.lose.CompareAndSwap(true, false) {
		return errors.New("commit acknowledgement lost")
	}
	return nil
}

func TestOpenAIConsumptionCommitAcknowledgementLoss(t *testing.T) {
	db := consumptionTestDB(t)
	var schema string
	require.NoError(t, db.QueryRow(`SELECT current_schema()`).Scan(&schema))
	base, err := pq.NewConnector(os.Getenv("SCOPED_ADMIN_TEST_DSN") + " search_path=" + schema)
	require.NoError(t, err)
	connector := &consumptionLostAckConnector{Connector: base}
	connector.lose.Store(true)
	faultDB := sql.OpenDB(connector)
	t.Cleanup(func() { require.NoError(t, faultDB.Close()) })
	command := consumptionCommand("commit-ack-loss")
	_, err = NewUsageBillingRepository(nil, faultDB).Apply(t.Context(), command)
	require.ErrorContains(t, err, "commit acknowledgement lost")
	// A fresh connection cannot know whether the preceding COMMIT succeeded.
	// Replaying its frozen command must recover exactly one debit and statistic.
	result, err := NewUsageBillingRepository(nil, db).Apply(t.Context(), command)
	require.NoError(t, err)
	require.False(t, result.Applied)
	var balance, cost float64
	var requests int64
	require.NoError(t, db.QueryRow(`SELECT (SELECT balance FROM users WHERE id=1),SUM(cost_usd),SUM(requests) FROM openai_consumption_daily`).Scan(&balance, &cost, &requests))
	require.Equal(t, 98.0, balance)
	require.InDelta(t, .2, cost, 1e-10)
	require.Equal(t, int64(1), requests)
}

func TestOpenAIConsumptionCancellationRollsBackDebit(t *testing.T) {
	db := consumptionTestDB(t)
	blocker, err := db.BeginTx(t.Context(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = blocker.Rollback() })
	require.NoError(t, lockOpenAIConsumptionMember(t.Context(), blocker, "member"))
	var schema string
	require.NoError(t, db.QueryRow(`SELECT current_schema()`).Scan(&schema))
	app := "cancel_" + schema
	cancelDB, err := sql.Open("postgres", os.Getenv("SCOPED_ADMIN_TEST_DSN")+" search_path="+schema+" application_name="+app)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cancelDB.Close()) })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, err := NewUsageBillingRepository(nil, cancelDB).Apply(ctx, consumptionCommand("cancelled"))
		finished <- err
	}()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiting bool
		require.NoError(t, db.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE application_name=$1 AND wait_event_type='Lock')`, app).Scan(&waiting))
		if waiting {
			break
		}
		select {
		case err := <-finished:
			t.Fatalf("transaction exited before lock cancellation: %v", err)
		case <-deadline.C:
			t.Fatal("transaction did not reach the held member lock")
		case <-ticker.C:
		}
	}
	cancel()
	select {
	case err := <-finished:
		require.Error(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled transaction did not exit")
	}
	require.NoError(t, blocker.Rollback())
	var balance float64
	var records int
	require.NoError(t, db.QueryRow(`SELECT (SELECT balance FROM users WHERE id=1),(SELECT count(*) FROM openai_consumption)`).Scan(&balance, &records))
	require.Equal(t, 100.0, balance)
	require.Zero(t, records)
}

func TestOpenAIConsumptionConcurrentReverseMemberBatches(t *testing.T) {
	db := consumptionTestDB(t)
	_, err := db.Exec(`CREATE FUNCTION pause_consumption_insert() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN PERFORM pg_sleep(0.01); RETURN NEW; END $$;
	CREATE TRIGGER pause_consumption_insert BEFORE INSERT ON openai_consumption FOR EACH ROW EXECUTE FUNCTION pause_consumption_insert()`)
	require.NoError(t, err)
	ready := make(chan struct{})
	finished := make(chan error, 12)
	var workers sync.WaitGroup
	for worker := range 12 {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-ready
			first := consumptionCommand(fmt.Sprintf("batch-%d-first", worker))
			second := consumptionCommand(fmt.Sprintf("batch-%d-second", worker))
			first.OpenAIConsumption.MemberIdentity = "a"
			second.OpenAIConsumption.MemberIdentity = "b"
			commands := []*service.UsageBillingCommand{first, second}
			if worker%2 != 0 {
				commands[0], commands[1] = commands[1], commands[0]
			}
			_, err := NewUsageBillingRepository(nil, db).ApplyBatch(t.Context(), commands)
			finished <- err
		}()
	}
	close(ready)
	workers.Wait()
	close(finished)
	for err := range finished {
		require.NoError(t, err)
	}
	var balance, cost float64
	var requests int64
	require.NoError(t, db.QueryRow(`SELECT (SELECT balance FROM users WHERE id=1),SUM(cost_usd),SUM(requests) FROM openai_consumption_daily`).Scan(&balance, &cost, &requests))
	require.Equal(t, 52.0, balance)
	require.InDelta(t, 4.8, cost, 1e-10)
	require.Equal(t, int64(24), requests)
}
