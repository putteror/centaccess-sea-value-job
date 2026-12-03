package service

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/putteror/sea-value/internal/config"
	"github.com/putteror/sea-value/internal/core/model"
	"github.com/putteror/sea-value/internal/core/port"
)

type ExportResult struct {
	Filename    string
	Content     []byte
	RecordCount int
}

type AttendanceSyncService interface {
	SyncAttendance(ctx context.Context, start time.Time, end time.Time, updateWatermark bool) error
	ExportAttendanceTXT(ctx context.Context, start, end time.Time, deviceIDs []string) (*ExportResult, error)
	ExportOvertimeTXT(ctx context.Context, start, end time.Time, deviceIDs []string) (*ExportResult, error)
}

type attendanceSyncServiceImpl struct {
	cfg       *config.Config
	apiClient port.CentAccessAPIPort
	storage   port.StoragePort
}

func NewAttendanceSyncService(cfg *config.Config, apiClient port.CentAccessAPIPort, storage port.StoragePort) AttendanceSyncService {
	return &attendanceSyncServiceImpl{
		cfg:       cfg,
		apiClient: apiClient,
		storage:   storage,
	}
}

func isRecordAlreadySynced(recTime, lastSyncTime time.Time) bool {
	if lastSyncTime.IsZero() {
		return false
	}
	if !recTime.After(lastSyncTime) {
		return true
	}
	// Guard against subsecond/millisecond discrepancies where watermark was saved at second-level
	if recTime.Truncate(time.Second).Equal(lastSyncTime.Truncate(time.Second)) || recTime.Truncate(time.Second).Before(lastSyncTime.Truncate(time.Second)) {
		return true
	}
	return false
}

func isOTDevice(deviceName, deviceID, deviceCode string, targetNames, targetIDs, targetCodes []string) bool {
	trimmedCode := strings.TrimSpace(deviceCode)
	for _, code := range targetCodes {
		tCode := strings.TrimSpace(code)
		if tCode != "" && trimmedCode != "" && strings.EqualFold(trimmedCode, tCode) {
			return true
		}
	}

	trimmedID := strings.TrimSpace(deviceID)
	for _, id := range targetIDs {
		tID := strings.TrimSpace(id)
		if tID != "" && (strings.EqualFold(trimmedID, tID) || (trimmedCode != "" && strings.EqualFold(trimmedCode, tID))) {
			return true
		}
	}

	trimmedName := strings.TrimSpace(deviceName)
	lowerName := strings.ToLower(trimmedName)
	lowerCode := strings.ToLower(trimmedCode)
	for _, name := range targetNames {
		tName := strings.TrimSpace(name)
		if tName != "" {
			lowerTarget := strings.ToLower(tName)
			if strings.EqualFold(trimmedName, tName) || strings.Contains(lowerName, lowerTarget) {
				return true
			}
			if trimmedCode != "" && (strings.EqualFold(trimmedCode, tName) || strings.Contains(lowerCode, lowerTarget)) {
				return true
			}
		}
	}
	return false
}

func isHelpDevice(deviceName, deviceID, deviceCode string, helpLookup map[string]bool) bool {
	if len(helpLookup) == 0 {
		return false
	}
	if id := strings.ToLower(strings.TrimSpace(deviceID)); id != "" && helpLookup[id] {
		return true
	}
	if code := strings.ToLower(strings.TrimSpace(deviceCode)); code != "" && helpLookup[code] {
		return true
	}
	if name := strings.ToLower(strings.TrimSpace(deviceName)); name != "" && helpLookup[name] {
		return true
	}
	return false
}

func buildHelpDeviceLookup(devices []model.DeviceItem) map[string]bool {
	lookup := make(map[string]bool)
	for _, d := range devices {
		if !d.IsHelp {
			continue
		}
		if id := strings.ToLower(strings.TrimSpace(d.ID)); id != "" {
			lookup[id] = true
		}
		if code := strings.ToLower(strings.TrimSpace(d.GetCode())); code != "" {
			lookup[code] = true
		}
		if name := strings.ToLower(strings.TrimSpace(d.Name)); name != "" {
			lookup[name] = true
		}
	}
	return lookup
}

func (s *attendanceSyncServiceImpl) SyncAttendance(ctx context.Context, start time.Time, end time.Time, updateWatermark bool) error {
	now := time.Now()
	if end.IsZero() {
		end = now
	}

	if start.IsZero() {
		// Use earliest attendance last sync time across all enabled devices, or fallback to configured initial lookback
		if earliest, ok := s.cfg.GetEarliestDeviceSyncTime("attendance"); ok && !earliest.IsZero() {
			start = earliest
		} else {
			start = s.cfg.GetInitialSyncTime("attendance")
		}
	}

	log.Printf("[ACCESS RECORDS SYNC] Fetching access records from %s to %s (updateWatermark: %v)...\n", start.Format("2006-01-02 15:04:05"), end.Format("2006-01-02 15:04:05"), updateWatermark)

	allRecords, err := s.apiClient.FetchAccessRecords(ctx, start, end)
	if err != nil {
		return fmt.Errorf("failed to fetch access records: %w", err)
	}

	if len(allRecords) == 0 {
		log.Println("[ACCESS RECORDS SYNC] No access records found from API for the given time range.")
		if updateWatermark {
			// Update devices attendance last sync time to end if cron run and no new records
			_ = s.cfg.UpdateDevicesAttendanceSyncTime(nil, end)
		}
		return nil
	}

	// Determine OT device filters
	otNames := s.cfg.Jobs.Overtime.TargetDeviceNames
	if len(otNames) == 0 {
		otNames = s.cfg.Jobs.Attendance.ExcludeDeviceNames
	}
	otIDs := s.cfg.Jobs.Overtime.TargetDeviceIDs
	if len(otIDs) == 0 {
		otIDs = s.cfg.Jobs.Attendance.ExcludeDeviceIDs
	}
	otCodes := s.cfg.Jobs.Overtime.TargetDeviceCodes
	if len(otCodes) == 0 {
		otCodes = s.cfg.Jobs.Attendance.ExcludeDeviceCodes
	}

	// Split into Attendance (General) and Overtime (OT Gate) & track per-device max timestamps
	var attendanceRecords []model.AccessRecord
	var overtimeRecords []model.AccessRecord
	deviceMaxTimes := make(map[string]time.Time)

	// Build map of existing attendance last sync times and code lookup per device
	allDevices := s.cfg.GetDevices()
	helpDeviceLookup := buildHelpDeviceLookup(allDevices)
	deviceLastSyncMap := make(map[string]time.Time)
	deviceCodeLookup := make(map[string]string)
	for _, d := range allDevices {
		code := d.GetCode()
		if code != "" {
			if d.ID != "" {
				deviceCodeLookup[strings.TrimSpace(d.ID)] = code
			}
			if d.Name != "" {
				deviceCodeLookup[strings.TrimSpace(d.Name)] = code
			}
		}

		timeStr := strings.TrimSpace(d.AttendanceLastSyncTime)
		if timeStr == "" {
			timeStr = strings.TrimSpace(d.LastSyncTime)
		}
		if timeStr != "" {
			for _, fmtStr := range []string{time.RFC3339, "2006-01-02T15:04:05", "2006-01-02 15:04:05"} {
				if t, err := time.Parse(fmtStr, timeStr); err == nil && !t.IsZero() {
					if d.ID != "" {
						deviceLastSyncMap[strings.TrimSpace(d.ID)] = t
					}
					if code != "" {
						deviceLastSyncMap[strings.TrimSpace(code)] = t
					}
					if d.Name != "" {
						deviceLastSyncMap[strings.TrimSpace(d.Name)] = t
					}
					break
				}
			}
		}
	}

	for _, r := range allRecords {
		// Filter to only include successful access records (skip FAILED, DENIED, etc.)
		if r.Result != "" && !strings.EqualFold(strings.TrimSpace(r.Result), "SUCCESS") {
			continue
		}

		devID := strings.TrimSpace(r.AccessControlDeviceID)
		devName := strings.TrimSpace(r.AccessControlDeviceName)

		// Enrich AccessControlDeviceCode from local device registry if API response did not provide it
		if r.AccessControlDeviceCode == "" {
			if c, ok := deviceCodeLookup[devID]; ok {
				r.AccessControlDeviceCode = c
			} else if c, ok := deviceCodeLookup[devName]; ok {
				r.AccessControlDeviceCode = c
			}
		}
		devCode := strings.TrimSpace(r.AccessControlDeviceCode)

		// If this device was already synced up to a later or equal timestamp, skip this record
		if updateWatermark {
			var lastTime time.Time
			var hasLastTime bool

			if t, exists := deviceLastSyncMap[devID]; exists && !t.IsZero() {
				lastTime, hasLastTime = t, true
			} else if devCode != "" && deviceLastSyncMap[devCode] != (time.Time{}) {
				lastTime, hasLastTime = deviceLastSyncMap[devCode], true
			} else if t, exists := deviceLastSyncMap[devName]; exists && !t.IsZero() {
				lastTime, hasLastTime = t, true
			} else {
				// Substring / case-insensitive device matching fallback
				for _, d := range s.cfg.GetDevices() {
					if devName != "" && d.Name != "" && (strings.EqualFold(d.Name, devName) || strings.Contains(strings.ToLower(d.Name), strings.ToLower(devName)) || strings.Contains(strings.ToLower(devName), strings.ToLower(d.Name))) {
						if t, exists := deviceLastSyncMap[strings.TrimSpace(d.ID)]; exists && !t.IsZero() {
							lastTime, hasLastTime = t, true
							break
						}
					}
				}
			}

			if hasLastTime && isRecordAlreadySynced(r.RecordTime, lastTime) {
				continue
			}
		}

		// Track max record timestamp per device only for new processed records
		if devID != "" && r.RecordTime.After(deviceMaxTimes[devID]) {
			deviceMaxTimes[devID] = r.RecordTime
		}
		if devCode != "" && r.RecordTime.After(deviceMaxTimes[devCode]) {
			deviceMaxTimes[devCode] = r.RecordTime
		}
		if devName != "" && r.RecordTime.After(deviceMaxTimes[devName]) {
			deviceMaxTimes[devName] = r.RecordTime
		}

		// Exclude dedicated Help devices from both Attendance and Overtime files
		if isHelpDevice(r.AccessControlDeviceName, r.AccessControlDeviceID, r.AccessControlDeviceCode, helpDeviceLookup) {
			continue
		}

		// Skip records without a PersonCode so they are not written to .txt files
		if strings.TrimSpace(r.PersonCode) == "" {
			continue
		}

		if isOTDevice(r.AccessControlDeviceName, r.AccessControlDeviceID, r.AccessControlDeviceCode, otNames, otIDs, otCodes) {
			overtimeRecords = append(overtimeRecords, r)
		} else {
			attendanceRecords = append(attendanceRecords, r)
		}
	}

	var writeErr error

	// 1. Write non-OT attendance records to data/attendance/
	if len(attendanceRecords) > 0 {
		attPath, err := s.storage.WriteAttendanceRecords(ctx, attendanceRecords, end)
		if err != nil {
			log.Printf("[ERROR] Failed to write attendance records: %v\n", err)
			writeErr = err
		} else {
			log.Printf("[ATTENDANCE SYNC] Written %d records to '%s'\n", len(attendanceRecords), attPath)
		}
	} else {
		log.Printf("[ATTENDANCE SYNC] 0 non-OT records found in %d total fetched records.\n", len(allRecords))
	}

	// 2. Write OT gate records to data/overtime/
	if len(overtimeRecords) > 0 {
		otPath, err := s.storage.WriteOvertimeRecords(ctx, overtimeRecords, end)
		if err != nil {
			log.Printf("[ERROR] Failed to write overtime gate records: %v\n", err)
			if writeErr == nil {
				writeErr = err
			}
		} else {
			log.Printf("[OVERTIME GATE SYNC] Written %d records to '%s'\n", len(overtimeRecords), otPath)
		}
	} else {
		log.Printf("[OVERTIME GATE SYNC] 0 OT gate records matched in %d total fetched records.\n", len(allRecords))
	}

	// Update devices attendance last sync time watermarks strictly if updateWatermark is enabled (Cron)
	if updateWatermark {
		_ = s.cfg.UpdateDevicesAttendanceSyncTime(deviceMaxTimes, end)
	}

	return writeErr
}

func (s *attendanceSyncServiceImpl) ExportAttendanceTXT(ctx context.Context, start, end time.Time, deviceIDs []string) (*ExportResult, error) {
	return s.exportAccessRecordsTXT(ctx, false, start, end, deviceIDs)
}

func (s *attendanceSyncServiceImpl) ExportOvertimeTXT(ctx context.Context, start, end time.Time, deviceIDs []string) (*ExportResult, error) {
	return s.exportAccessRecordsTXT(ctx, true, start, end, deviceIDs)
}

func (s *attendanceSyncServiceImpl) exportAccessRecordsTXT(ctx context.Context, isOvertime bool, start, end time.Time, deviceIDs []string) (*ExportResult, error) {
	bkk := model.GetBangkokLocation()
	now := time.Now().In(bkk)
	if start.IsZero() {
		start = time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, bkk)
	}
	if end.IsZero() {
		end = now
	}

	allRecords, err := s.apiClient.FetchAccessRecords(ctx, start, end)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch access records: %w", err)
	}

	deviceFilterMap := make(map[string]bool)
	for _, id := range deviceIDs {
		trimmed := strings.TrimSpace(id)
		if trimmed != "" {
			deviceFilterMap[trimmed] = true
		}
	}

	otNames := s.cfg.Jobs.Overtime.TargetDeviceNames
	if len(otNames) == 0 {
		otNames = s.cfg.Jobs.Attendance.ExcludeDeviceNames
	}
	otIDs := s.cfg.Jobs.Overtime.TargetDeviceIDs
	if len(otIDs) == 0 {
		otIDs = s.cfg.Jobs.Attendance.ExcludeDeviceIDs
	}
	otCodes := s.cfg.Jobs.Overtime.TargetDeviceCodes
	if len(otCodes) == 0 {
		otCodes = s.cfg.Jobs.Attendance.ExcludeDeviceCodes
	}

	exportDevices := s.cfg.GetDevices()
	helpDeviceLookup := buildHelpDeviceLookup(exportDevices)
	deviceCodeLookup := make(map[string]string)
	for _, d := range exportDevices {
		code := d.GetCode()
		if code != "" {
			if d.ID != "" {
				deviceCodeLookup[strings.TrimSpace(d.ID)] = code
			}
			if d.Name != "" {
				deviceCodeLookup[strings.TrimSpace(d.Name)] = code
			}
		}
	}

	var filteredRecords []model.AccessRecord
	for _, r := range allRecords {
		// Filter to only include successful access records with a PersonCode
		if r.Result != "" && !strings.EqualFold(strings.TrimSpace(r.Result), "SUCCESS") {
			continue
		}
		if strings.TrimSpace(r.PersonCode) == "" {
			continue
		}

		devID := strings.TrimSpace(r.AccessControlDeviceID)
		devName := strings.TrimSpace(r.AccessControlDeviceName)

		if r.AccessControlDeviceCode == "" {
			if c, ok := deviceCodeLookup[devID]; ok {
				r.AccessControlDeviceCode = c
			} else if c, ok := deviceCodeLookup[devName]; ok {
				r.AccessControlDeviceCode = c
			}
		}
		devCode := strings.TrimSpace(r.AccessControlDeviceCode)

		if len(deviceFilterMap) > 0 && !deviceFilterMap[devID] && !deviceFilterMap[devCode] && !deviceFilterMap[devName] {
			continue
		}

		// Exclude dedicated Help devices from both Attendance and Overtime exports
		if isHelpDevice(r.AccessControlDeviceName, r.AccessControlDeviceID, r.AccessControlDeviceCode, helpDeviceLookup) {
			continue
		}

		isOT := isOTDevice(r.AccessControlDeviceName, r.AccessControlDeviceID, r.AccessControlDeviceCode, otNames, otIDs, otCodes)
		if isOvertime && !isOT {
			continue
		}
		if !isOvertime && isOT {
			continue
		}

		filteredRecords = append(filteredRecords, r)
	}

	prefix := "AT"
	if isOvertime {
		prefix = "OT"
	}

	content := model.FormatAccessRecordsToTXT(filteredRecords)
	filename := model.GenerateTXTFilename(prefix, start, end)

	return &ExportResult{
		Filename:    filename,
		Content:     []byte(content),
		RecordCount: len(filteredRecords),
	}, nil
}
