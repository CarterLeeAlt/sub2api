package service

import (
	"context"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/util/logredact"
	"github.com/google/uuid"
)

const (
	auditLogQueueCapacity = 4096
	auditLogBatchSize     = 100
	auditLogFlushInterval = time.Second
	auditLogWriteTimeout  = 5 * time.Second
	auditLogRetryMaxDelay = 30 * time.Second
	auditLogClearTimeout  = 5 * time.Second

	auditRetentionCheckInterval = 24 * time.Hour
	auditRetentionStartupDelay  = 5 * time.Minute
	auditRetentionBatchSize     = 5000
)

// AuditLogService 管理面操作审计日志服务。
// 写入端为非阻塞异步批量落库（不拖慢管理请求）；
// 读取端提供分页查询；清空端点由 handler 层做 TOTP 强校验后调用 ClearAll。
type AuditLogService struct {
	repo           AuditLogRepository
	settingService *SettingService

	mu      sync.Mutex
	started bool
	queue   []*AuditLog
	wake    chan struct{}
	health  AuditLogHealth

	writeGate chan struct{}

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

type AuditLogHealth struct {
	Pending       int        `json:"pending"`
	Capacity      int        `json:"capacity"`
	Dropped       uint64     `json:"dropped"`
	OldestPending *time.Time `json:"oldest_pending_at,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	LastErrorAt   *time.Time `json:"last_error_at,omitempty"`
	Retrying      bool       `json:"retrying"`
}

func NewAuditLogService(repo AuditLogRepository, settingService *SettingService) *AuditLogService {
	ctx, cancel := context.WithCancel(context.Background())
	return &AuditLogService{
		repo:           repo,
		settingService: settingService,
		queue:          make([]*AuditLog, 0, auditLogQueueCapacity),
		wake:           make(chan struct{}, 1),
		writeGate:      make(chan struct{}, 1),
		ctx:            ctx,
		cancel:         cancel,
	}
}

// Start 启动异步写入与保留期清理协程。
func (s *AuditLogService) Start() {
	if s == nil || s.repo == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started || s.ctx.Err() != nil {
		return
	}
	s.started = true
	s.wg.Add(2)
	go s.runWriter()
	go s.runRetentionLoop()
}

// Stop 停止服务并尽量落盘队列中剩余记录。
func (s *AuditLogService) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.cancel()
	s.mu.Unlock()
	s.wg.Wait()
}

// Record 将审计记录加入内存队列；队列满时丢弃新记录并计数。
func (s *AuditLogService) Record(entry *AuditLog) {
	if s == nil || entry == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx.Err() != nil {
		return
	}
	if len(s.queue) == cap(s.queue) {
		s.health.Dropped++
		return
	}
	queued := *entry
	queued.EventID = uuid.New()
	if queued.CreatedAt.IsZero() {
		queued.CreatedAt = time.Now().UTC()
	}
	s.queue = append(s.queue, &queued)
	if len(s.queue) == auditLogBatchSize {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

func (s *AuditLogService) Health() AuditLogHealth {
	s.mu.Lock()
	defer s.mu.Unlock()
	health := s.health
	health.Pending = len(s.queue)
	health.Capacity = cap(s.queue)
	var oldest time.Time
	for _, entry := range s.queue {
		if oldest.IsZero() || entry.CreatedAt.Before(oldest) {
			oldest = entry.CreatedAt
		}
	}
	if !oldest.IsZero() {
		health.OldestPending = &oldest
	}
	if health.LastErrorAt != nil {
		lastErrorAt := *health.LastErrorAt
		health.LastErrorAt = &lastErrorAt
	}
	return health
}

// List 分页查询审计日志。
func (s *AuditLogService) List(ctx context.Context, filter *AuditLogFilter) (*AuditLogList, error) {
	return s.repo.List(ctx, filter)
}

// GetByID 查询单条详情。
func (s *AuditLogService) GetByID(ctx context.Context, id int64) (*AuditLog, error) {
	return s.repo.GetByID(ctx, id)
}

// ClearAll 在调用方完成 TOTP 验证后，清空数据库和清理边界前已入队的操作审计。
func (s *AuditLogService) ClearAll(ctx context.Context, trace AuditLog) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, auditLogClearTimeout)
	defer cancel()
	stopCancel := context.AfterFunc(s.ctx, cancel)
	defer stopCancel()

	if err := s.lockWriter(ctx); err != nil {
		return 0, err
	}
	defer func() { <-s.writeGate }()
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}

	// 只写完此刻已入队的记录。之后入队的记录等清理提交后再写入。
	s.mu.Lock()
	remaining := len(s.queue)
	s.mu.Unlock()
	for remaining > 0 {
		written, err := s.flushBatch(ctx, remaining)
		if err != nil {
			return 0, fmt.Errorf("flush pending audit logs before clearing: %w", err)
		}
		remaining -= written
	}

	trace.Action = AuditActionAuditLogClear
	return s.repo.ClearAllWithAudit(ctx, trace)
}

func (s *AuditLogService) runWriter() {
	defer s.wg.Done()

	ticker := time.NewTicker(auditLogFlushInterval)
	defer ticker.Stop()

	var retryAt time.Time
	retryDelay := auditLogFlushInterval
	for {
		select {
		case <-s.ctx.Done():
			ctx, cancel := context.WithTimeout(context.Background(), auditLogWriteTimeout)
			for ctx.Err() == nil {
				if written, err := s.flush(ctx); err != nil || written == 0 {
					break
				}
			}
			cancel()
			if health := s.Health(); health.Pending > 0 {
				_, _ = fmt.Fprintf(os.Stderr, "time=%s level=WARN msg=\"audit log queue still pending at shutdown\" pending=%d\n",
					time.Now().Format(time.RFC3339Nano), health.Pending)
			}
			return
		case <-s.wake:
		case <-ticker.C:
		}
		if time.Now().Before(retryAt) {
			continue
		}
		for s.ctx.Err() == nil {
			written, err := s.flush(s.ctx)
			if err != nil {
				retryAt = time.Now().Add(retryDelay)
				retryDelay = min(retryDelay*2, auditLogRetryMaxDelay)
				break
			}
			retryDelay = auditLogFlushInterval
			if written < auditLogBatchSize {
				break
			}
		}
	}
}

func (s *AuditLogService) lockWriter(ctx context.Context) error {
	select {
	case s.writeGate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *AuditLogService) flush(ctx context.Context) (int, error) {
	if err := s.lockWriter(ctx); err != nil {
		return 0, err
	}
	defer func() { <-s.writeGate }()
	return s.flushBatch(ctx, auditLogBatchSize)
}

// flushBatch runs with writeGate held. Producers can still append to the queue.
func (s *AuditLogService) flushBatch(parent context.Context, limit int) (int, error) {
	if err := parent.Err(); err != nil {
		return 0, err
	}
	s.mu.Lock()
	size := min(len(s.queue), auditLogBatchSize, limit)
	batch := s.queue[:size:size]
	s.mu.Unlock()
	if len(batch) == 0 {
		return 0, nil
	}

	ctx, cancel := context.WithTimeout(parent, auditLogWriteTimeout)
	_, err := s.repo.BatchInsert(ctx, batch)
	cancel()
	if err != nil {
		if parent.Err() == nil {
			now := time.Now().UTC()
			detail := logredact.RedactText(err.Error())
			s.mu.Lock()
			s.health.LastError = detail
			s.health.LastErrorAt = &now
			s.health.Retrying = true
			s.mu.Unlock()
			_, _ = fmt.Fprintf(os.Stderr, "time=%s level=WARN msg=\"audit log flush failed\" err=%q batch=%d\n",
				now.Format(time.RFC3339Nano), detail, len(batch))
		}
		return 0, err
	}

	s.mu.Lock()
	copy(s.queue, s.queue[len(batch):])
	clear(s.queue[len(s.queue)-len(batch):])
	s.queue = s.queue[:len(s.queue)-len(batch)]
	s.health.Retrying = false
	s.mu.Unlock()
	return len(batch), nil
}

// runRetentionLoop 按保留期定期删除过期审计日志。
// 删除操作幂等，多实例并发执行无害，因此无需选主。
func (s *AuditLogService) runRetentionLoop() {
	defer s.wg.Done()

	startupTimer := time.NewTimer(auditRetentionStartupDelay)
	defer startupTimer.Stop()
	select {
	case <-s.ctx.Done():
		return
	case <-startupTimer.C:
	}

	ticker := time.NewTicker(auditRetentionCheckInterval)
	defer ticker.Stop()

	s.runRetentionOnce()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
			s.runRetentionOnce()
		}
	}
}

func (s *AuditLogService) runRetentionOnce() {
	ctx, cancel := context.WithTimeout(s.ctx, 10*time.Minute)
	defer cancel()

	days := 0
	if s.settingService != nil {
		days = s.settingService.GetAuditLogRetentionDays(ctx)
	}
	if days <= 0 {
		return // 0 或负值表示永久保留，仅支持手动清空
	}
	cutoff := time.Now().UTC().AddDate(0, 0, -days)
	for {
		deleted, err := s.repo.DeleteBefore(ctx, cutoff, auditRetentionBatchSize)
		if err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "time=%s level=WARN msg=\"audit log retention cleanup failed\" err=%v\n",
				time.Now().Format(time.RFC3339Nano), err)
			return
		}
		if deleted == 0 {
			return
		}
	}
}
