package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/putteror/sea-value/internal/core/model"
	"github.com/putteror/sea-value/internal/core/service"
)

func TestParseExplicitTimeRange_BangkokLocation(t *testing.T) {
	bkk := model.GetBangkokLocation()

	startStr := "2026-11-02T00:00"
	endStr := "2026-11-02T13:00"

	start, end := parseExplicitTimeRange(startStr, endStr)

	expectedStart := time.Date(2026, 11, 2, 0, 0, 0, 0, bkk)
	expectedEnd := time.Date(2026, 11, 2, 13, 0, 0, 0, bkk)

	if !start.Equal(expectedStart) {
		t.Errorf("expected start %v, got %v", expectedStart, start)
	}
	if !end.Equal(expectedEnd) {
		t.Errorf("expected end %v, got %v", expectedEnd, end)
	}

	// Verify RFC3339 offset is +07:00 and not Z
	if formattedStart := start.Format(time.RFC3339); formattedStart != "2026-11-02T00:00:00+07:00" {
		t.Errorf("expected RFC3339 start 2026-11-02T00:00:00+07:00, got %s", formattedStart)
	}
	if formattedEnd := end.Format(time.RFC3339); formattedEnd != "2026-11-02T13:00:00+07:00" {
		t.Errorf("expected RFC3339 end 2026-11-02T13:00:00+07:00, got %s", formattedEnd)
	}
}

func TestParseExplicitTimeRange_EmptyDefaultToMidnightBangkok(t *testing.T) {
	bkk := model.GetBangkokLocation()
	now := time.Now().In(bkk)

	start, _ := parseExplicitTimeRange("", "")

	expectedStartMidnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, bkk)
	if !start.Equal(expectedStartMidnight) {
		t.Errorf("expected default start midnight %v, got %v", expectedStartMidnight, start)
	}
}

type mockAttendanceSyncService struct {
	exportFn func(ctx context.Context, start, end time.Time, deviceIDs []string) (*service.ExportResult, error)
}

func (m *mockAttendanceSyncService) SyncAttendance(ctx context.Context, start, end time.Time, updateWatermark bool) error {
	return nil
}
func (m *mockAttendanceSyncService) ExportAttendanceTXT(ctx context.Context, start, end time.Time, deviceIDs []string) (*service.ExportResult, error) {
	return m.exportFn(ctx, start, end, deviceIDs)
}
func (m *mockAttendanceSyncService) ExportOvertimeTXT(ctx context.Context, start, end time.Time, deviceIDs []string) (*service.ExportResult, error) {
	return m.exportFn(ctx, start, end, deviceIDs)
}

func TestExportJobLifecycle_ProgressAndDownload(t *testing.T) {
	gate := make(chan struct{})
	h := &ConfigHandler{
		attendanceService: &mockAttendanceSyncService{
			exportFn: func(ctx context.Context, start, end time.Time, deviceIDs []string) (*service.ExportResult, error) {
				if cb := model.ProgressFromContext(ctx); cb != nil {
					cb(model.FetchProgress{Page: 1, TotalPage: 4, Fetched: 2000, Total: 7500})
				}
				<-gate
				if cb := model.ProgressFromContext(ctx); cb != nil {
					cb(model.FetchProgress{Page: 4, TotalPage: 4, Fetched: 7500, Total: 7500})
				}
				return &service.ExportResult{
					Filename:    "AT_20261203_1430.txt",
					Content:     []byte("EMP001 20261203 080000 Gate1\r\n"),
					RecordCount: 1,
				}, nil
			},
		},
	}

	// 1. Start export job
	reqStart := httptest.NewRequest(http.MethodPost, "/api/sync/export-txt/start", bytes.NewBufferString(`{"service":"attendance","start":"2026-12-03T00:00","end":"2026-12-03T14:30"}`))
	reqStart.Header.Set("Content-Type", "application/json")
	recStart := httptest.NewRecorder()
	h.StartExportTXT(recStart, reqStart)
	if recStart.Code != http.StatusOK {
		t.Fatalf("expected 200 from StartExportTXT, got %d", recStart.Code)
	}

	var startResp struct {
		JobID string `json:"jobId"`
	}
	if err := json.Unmarshal(recStart.Body.Bytes(), &startResp); err != nil || startResp.JobID == "" {
		t.Fatalf("invalid start response: %s", recStart.Body.String())
	}

	// Wait briefly for page 1 progress to be recorded
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snap, ok := h.getExportJobs().getSnapshot(startResp.JobID)
		if ok && snap.Page == 1 && snap.TotalPage == 4 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 2. Check status mid-flight
	reqStatus := httptest.NewRequest(http.MethodGet, "/api/sync/export-txt/status?jobId="+startResp.JobID, nil)
	recStatus := httptest.NewRecorder()
	h.GetExportTXTStatus(recStatus, reqStatus)
	var midStatus map[string]interface{}
	_ = json.Unmarshal(recStatus.Body.Bytes(), &midStatus)
	if midStatus["status"] != "running" || int(midStatus["page"].(float64)) != 1 || int(midStatus["totalPage"].(float64)) != 4 || int(midStatus["percent"].(float64)) != 25 {
		t.Fatalf("unexpected mid-flight status: %+v", midStatus)
	}

	// Allow job to finish
	close(gate)
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		snap, ok := h.getExportJobs().getSnapshot(startResp.JobID)
		if ok && snap.Status == exportStatusDone {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// 3. Download file
	reqDl := httptest.NewRequest(http.MethodGet, "/api/sync/export-txt/download?jobId="+startResp.JobID, nil)
	recDl := httptest.NewRecorder()
	h.DownloadExportTXT(recDl, reqDl)
	if recDl.Code != http.StatusOK {
		t.Fatalf("expected 200 from DownloadExportTXT, got %d (%s)", recDl.Code, recDl.Body.String())
	}
	if recDl.Body.String() != "EMP001 20261203 080000 Gate1\r\n" {
		t.Errorf("unexpected downloaded content: %q", recDl.Body.String())
	}

	// Job should be cleaned up after download
	if _, exists := h.getExportJobs().getSnapshot(startResp.JobID); exists {
		t.Errorf("expected job %s to be deleted after download", startResp.JobID)
	}
}

func TestExportJobCancel(t *testing.T) {
	ctxCancelled := make(chan struct{})
	h := &ConfigHandler{
		attendanceService: &mockAttendanceSyncService{
			exportFn: func(ctx context.Context, start, end time.Time, deviceIDs []string) (*service.ExportResult, error) {
				<-ctx.Done()
				close(ctxCancelled)
				return nil, ctx.Err()
			},
		},
	}

	reqStart := httptest.NewRequest(http.MethodPost, "/api/sync/export-txt/start", bytes.NewBufferString(`{"service":"attendance"}`))
	reqStart.Header.Set("Content-Type", "application/json")
	recStart := httptest.NewRecorder()
	h.StartExportTXT(recStart, reqStart)

	var startResp struct {
		JobID string `json:"jobId"`
	}
	_ = json.Unmarshal(recStart.Body.Bytes(), &startResp)

	reqCancel := httptest.NewRequest(http.MethodPost, "/api/sync/export-txt/cancel?jobId="+startResp.JobID, nil)
	recCancel := httptest.NewRecorder()
	h.CancelExportTXT(recCancel, reqCancel)
	if recCancel.Code != http.StatusOK {
		t.Fatalf("expected 200 from CancelExportTXT, got %d", recCancel.Code)
	}

	select {
	case <-ctxCancelled:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected export context to be cancelled")
	}
}


