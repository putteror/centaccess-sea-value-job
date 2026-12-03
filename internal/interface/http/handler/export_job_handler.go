package handler

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/putteror/sea-value/internal/core/model"
	"github.com/putteror/sea-value/internal/core/service"
)

const exportJobTTL = 10 * time.Minute

type exportJobStatus string

const (
	exportStatusRunning   exportJobStatus = "running"
	exportStatusDone      exportJobStatus = "done"
	exportStatusError     exportJobStatus = "error"
	exportStatusCancelled exportJobStatus = "cancelled"
)

type exportJob struct {
	ID          string
	Status      exportJobStatus
	Page        int
	TotalPage   int
	Fetched     int
	Total       int
	Filename    string
	RecordCount int
	Content     []byte
	Error       string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	cancel      context.CancelFunc
}

type exportJobStore struct {
	mu   sync.RWMutex
	jobs map[string]*exportJob
}

func newExportJobStore() *exportJobStore {
	return &exportJobStore{
		jobs: make(map[string]*exportJob),
	}
}

func (h *ConfigHandler) getExportJobs() *exportJobStore {
	if h.exportJobs == nil {
		h.exportJobs = newExportJobStore()
	}
	return h.exportJobs
}

func generateExportJobID() string {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("exp_%d", time.Now().UnixNano())
	}
	return "exp_" + hex.EncodeToString(b)
}

func (s *exportJobStore) cleanupExpiredLocked(now time.Time) {
	for id, job := range s.jobs {
		if job.Status != exportStatusRunning && now.Sub(job.UpdatedAt) > exportJobTTL {
			delete(s.jobs, id)
		}
	}
}

func (s *exportJobStore) create(cancel context.CancelFunc) *exportJob {
	now := time.Now()
	job := &exportJob{
		ID:        generateExportJobID(),
		Status:    exportStatusRunning,
		CreatedAt: now,
		UpdatedAt: now,
		cancel:    cancel,
	}
	s.mu.Lock()
	s.cleanupExpiredLocked(now)
	s.jobs[job.ID] = job
	s.mu.Unlock()
	return job
}

func (s *exportJobStore) updateProgress(id string, p model.FetchProgress) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, ok := s.jobs[id]
	if !ok || job.Status != exportStatusRunning {
		return
	}
	job.Page = p.Page
	job.TotalPage = p.TotalPage
	job.Fetched = p.Fetched
	job.Total = p.Total
	job.UpdatedAt = time.Now()
}

func (s *exportJobStore) finishSuccess(id string, res *service.ExportResult) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, ok := s.jobs[id]
	if !ok || job.Status == exportStatusCancelled {
		return
	}
	job.Status = exportStatusDone
	job.Filename = res.Filename
	job.RecordCount = res.RecordCount
	job.Content = res.Content
	job.UpdatedAt = time.Now()
}

func (s *exportJobStore) finishError(id string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, ok := s.jobs[id]
	if !ok || job.Status == exportStatusCancelled {
		return
	}
	job.Status = exportStatusError
	job.Error = err.Error()
	job.UpdatedAt = time.Now()
}

func (s *exportJobStore) cancel(id string) bool {
	s.mu.Lock()
	job, ok := s.jobs[id]
	if !ok {
		s.mu.Unlock()
		return false
	}
	if job.Status == exportStatusRunning {
		job.Status = exportStatusCancelled
		job.UpdatedAt = time.Now()
		cancelFn := job.cancel
		s.mu.Unlock()
		if cancelFn != nil {
			cancelFn()
		}
		return true
	}
	s.mu.Unlock()
	return true
}

func (s *exportJobStore) getSnapshot(id string) (exportJob, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	job, ok := s.jobs[id]
	if !ok {
		return exportJob{}, false
	}
	return *job, true
}

func (s *exportJobStore) takeDownload(id string) (exportJob, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	job, ok := s.jobs[id]
	if !ok {
		return exportJob{}, false
	}
	copyJob := *job
	if job.Status == exportStatusDone {
		delete(s.jobs, id)
	}
	return copyJob, true
}

// StartExportTXT starts an asynchronous .txt export job and returns its jobId for progress polling.
func (h *ConfigHandler) StartExportTXT(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	req := decodeExportTXTRequest(r)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	store := h.getExportJobs()
	job := store.create(cancel)

	go func(jobID string) {
		defer cancel()
		progressCtx := model.WithProgressCallback(ctx, func(p model.FetchProgress) {
			store.updateProgress(jobID, p)
		})
		res, err := h.runExportTXT(progressCtx, req)
		if err != nil {
			store.finishError(jobID, err)
			return
		}
		store.finishSuccess(jobID, res)
	}(job.ID)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"jobId":  job.ID,
		"status": job.Status,
	})
}

// GetExportTXTStatus returns the current batch progress and status of an export job.
func (h *ConfigHandler) GetExportTXTStatus(w http.ResponseWriter, r *http.Request) {
	jobID := r.URL.Query().Get("jobId")
	if jobID == "" {
		http.Error(w, "Missing jobId", http.StatusBadRequest)
		return
	}

	job, ok := h.getExportJobs().getSnapshot(jobID)
	if !ok {
		http.Error(w, "Export job not found", http.StatusNotFound)
		return
	}

	percent := 0
	if job.Status == exportStatusDone {
		percent = 100
	} else if job.TotalPage > 0 {
		percent = (job.Page * 100) / job.TotalPage
		if percent > 99 {
			percent = 99
		}
	}

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"jobId":       job.ID,
		"status":      job.Status,
		"page":        job.Page,
		"totalPage":   job.TotalPage,
		"fetched":     job.Fetched,
		"total":       job.Total,
		"percent":     percent,
		"filename":    job.Filename,
		"recordCount": job.RecordCount,
		"error":       job.Error,
	})
}

// DownloadExportTXT streams the completed .txt export file and removes the job from memory.
func (h *ConfigHandler) DownloadExportTXT(w http.ResponseWriter, r *http.Request) {
	jobID := r.URL.Query().Get("jobId")
	if jobID == "" {
		http.Error(w, "Missing jobId", http.StatusBadRequest)
		return
	}

	job, ok := h.getExportJobs().takeDownload(jobID)
	if !ok {
		http.Error(w, "Export job not found or expired", http.StatusNotFound)
		return
	}
	if job.Status == exportStatusError {
		http.Error(w, fmt.Sprintf("Export failed: %s", job.Error), http.StatusInternalServerError)
		return
	}
	if job.Status != exportStatusDone {
		http.Error(w, "Export job is not ready yet", http.StatusConflict)
		return
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=\"%s\"", job.Filename))
	_, _ = w.Write(job.Content)
}

// CancelExportTXT cancels an in-flight export job.
func (h *ConfigHandler) CancelExportTXT(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	jobID := r.URL.Query().Get("jobId")
	if jobID == "" {
		http.Error(w, "Missing jobId", http.StatusBadRequest)
		return
	}

	_ = h.getExportJobs().cancel(jobID)

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"success": true,
		"jobId":   jobID,
	})
}
