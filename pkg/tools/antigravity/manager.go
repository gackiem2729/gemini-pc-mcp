package antigravity

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
)

const (
	JobStatusRunning   = "running"
	JobStatusCompleted = "completed"
	JobStatusFailed    = "failed"
	JobStatusCancelled = "cancelled"

	maxRetainedJobs = 20
	maxProgressLog  = 12
)

// JobSnapshot is a thread-safe, JSON-serializable view of an Antigravity job.
type JobSnapshot struct {
	JobID          string   `json:"job_id"`
	Status         string   `json:"status"`
	Workspace      string   `json:"workspace,omitempty"`
	ConversationID string   `json:"conversation_id,omitempty"`
	Project        string   `json:"project,omitempty"`
	Model          string   `json:"model,omitempty"`
	Summary        string   `json:"summary,omitempty"`
	Truncated      bool     `json:"truncated,omitempty"`
	RecentProgress []string `json:"recent_progress,omitempty"`
	Error          string   `json:"error,omitempty"`
	DurationMs     int64    `json:"duration_ms"`
}

type managedJob struct {
	id             string
	workspace      string
	conversationID string
	project        string
	model          string
	startedAt      time.Time
	cancel         context.CancelFunc
	doneCh         chan struct{}

	mu         sync.RWMutex
	status     string
	summary    string
	truncated  bool
	progress   []string
	errMsg     string
	finishedAt time.Time
}

func (j *managedJob) addProgress(line string) {
	if len(line) > 200 {
		line = line[:200] + "..."
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if len(j.progress) >= maxProgressLog {
		copy(j.progress, j.progress[1:])
		j.progress[len(j.progress)-1] = line
	} else {
		j.progress = append(j.progress, line)
	}
}

func (j *managedJob) snapshot() JobSnapshot {
	j.mu.RLock()
	defer j.mu.RUnlock()

	end := j.finishedAt
	if end.IsZero() {
		end = time.Now()
	}
	prog := make([]string, len(j.progress))
	copy(prog, j.progress)

	return JobSnapshot{
		JobID:          j.id,
		Status:         j.status,
		Workspace:      j.workspace,
		ConversationID: j.conversationID,
		Project:        j.project,
		Model:          j.model,
		Summary:        j.summary,
		Truncated:      j.truncated,
		RecentProgress: prog,
		Error:          j.errMsg,
		DurationMs:     end.Sub(j.startedAt).Milliseconds(),
	}
}

// JobManager coordinates concurrent Antigravity executions with sync-then-async
// waiting and long-polling to minimize Gemini Spark token and roundtrip overhead.
type JobManager struct {
	runner        Runner
	maxConcurrent int

	mu    sync.Mutex
	jobs  map[string]*managedJob
	order []string
}

// NewJobManager creates a new JobManager backed by runner.
func NewJobManager(runner Runner, maxConcurrent int) *JobManager {
	if maxConcurrent <= 0 {
		maxConcurrent = 2
	}
	return &JobManager{
		runner:        runner,
		maxConcurrent: maxConcurrent,
		jobs:          make(map[string]*managedJob),
	}
}

// Start launches an Antigravity job and waits synchronously up to syncWait.
// If the job finishes within syncWait, the completed snapshot is returned in one turn;
// otherwise the running snapshot (with job_id) is returned for async polling.
func (m *JobManager) Start(reqCtx context.Context, req RunRequest, syncWait time.Duration) (JobSnapshot, error) {
	m.mu.Lock()
	running := 0
	for _, j := range m.jobs {
		j.mu.RLock()
		if j.status == JobStatusRunning {
			running++
		}
		j.mu.RUnlock()
	}
	if running >= m.maxConcurrent {
		m.mu.Unlock()
		return JobSnapshot{}, fmt.Errorf("maximum %d concurrent Antigravity job(s) already running; wait or cancel an existing job first", m.maxConcurrent)
	}

	var idBytes [6]byte
	_, _ = rand.Read(idBytes[:])
	jobID := "agy_" + hex.EncodeToString(idBytes[:])

	timeout := req.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	jobCtx, cancel := context.WithTimeout(context.Background(), timeout)

	job := &managedJob{
		id:             jobID,
		workspace:      req.Workspace,
		conversationID: req.ConversationID,
		project:        req.Project,
		model:          req.Model,
		startedAt:      time.Now(),
		cancel:         cancel,
		doneCh:         make(chan struct{}),
		status:         JobStatusRunning,
	}
	m.jobs[jobID] = job
	m.order = append(m.order, jobID)
	m.pruneLocked()
	m.mu.Unlock()

	go func() {
		defer close(job.doneCh)
		defer cancel()

		res, err := m.runner.Run(jobCtx, req, job.addProgress)

		job.mu.Lock()
		job.finishedAt = time.Now()
		job.summary = res.Summary
		job.truncated = res.Truncated
		switch {
		case err == nil:
			job.status = JobStatusCompleted
		case errors.Is(err, context.Canceled):
			job.status = JobStatusCancelled
			job.errMsg = "job cancelled"
		case errors.Is(err, context.DeadlineExceeded):
			job.status = JobStatusFailed
			job.errMsg = fmt.Sprintf("job timed out after %s", timeout.Round(time.Second))
		default:
			job.status = JobStatusFailed
			job.errMsg = err.Error()
		}
		job.mu.Unlock()
	}()

	if syncWait > 0 {
		timer := time.NewTimer(syncWait)
		defer timer.Stop()
		select {
		case <-job.doneCh:
		case <-timer.C:
		case <-reqCtx.Done():
		}
	}

	return job.snapshot(), nil
}

// Status returns the job snapshot, optionally long-polling up to waitFor until completion.
func (m *JobManager) Status(reqCtx context.Context, jobID string, waitFor time.Duration) (JobSnapshot, error) {
	m.mu.Lock()
	job, ok := m.jobs[jobID]
	m.mu.Unlock()
	if !ok {
		return JobSnapshot{}, fmt.Errorf("unknown job_id %q", jobID)
	}

	if waitFor > 0 {
		select {
		case <-job.doneCh:
		default:
			timer := time.NewTimer(waitFor)
			defer timer.Stop()
			select {
			case <-job.doneCh:
			case <-timer.C:
			case <-reqCtx.Done():
			}
		}
	}
	return job.snapshot(), nil
}

// Cancel stops a single running job immediately.
func (m *JobManager) Cancel(jobID string) (JobSnapshot, error) {
	m.mu.Lock()
	job, ok := m.jobs[jobID]
	m.mu.Unlock()
	if !ok {
		return JobSnapshot{}, fmt.Errorf("unknown job_id %q", jobID)
	}
	job.cancel()
	select {
	case <-job.doneCh:
	case <-time.After(2 * time.Second):
	}
	return job.snapshot(), nil
}

// CancelAll cancels every currently running job (used by kill-switch and shutdown).
func (m *JobManager) CancelAll() {
	m.mu.Lock()
	running := make([]*managedJob, 0, len(m.jobs))
	for _, j := range m.jobs {
		j.mu.RLock()
		isRunning := j.status == JobStatusRunning
		j.mu.RUnlock()
		if isRunning {
			running = append(running, j)
		}
	}
	m.mu.Unlock()

	for _, j := range running {
		j.cancel()
	}
}

// ListJobs returns snapshots of recent jobs (newest first).
func (m *JobManager) ListJobs() []JobSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]JobSnapshot, 0, len(m.order))
	for i := len(m.order) - 1; i >= 0; i-- {
		if j, ok := m.jobs[m.order[i]]; ok {
			out = append(out, j.snapshot())
		}
	}
	return out
}

func (m *JobManager) pruneLocked() {
	for len(m.order) > maxRetainedJobs {
		oldestID := m.order[0]
		j, ok := m.jobs[oldestID]
		if ok {
			j.mu.RLock()
			isRunning := j.status == JobStatusRunning
			j.mu.RUnlock()
			if isRunning {
				break
			}
			delete(m.jobs, oldestID)
		}
		m.order = m.order[1:]
	}
}
