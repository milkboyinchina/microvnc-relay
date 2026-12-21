package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"strings"

	"github.com/milkboyinchina/microvnc-relay/internal/config"
	"github.com/milkboyinchina/microvnc-relay/internal/telemetry"
)

// handleDevicesList implements GET /api/v1/devices.
func (a *APIHandler) handleDevicesList(w http.ResponseWriter, _ *http.Request) {
	devices := a.cfg.GetDevices()
	var statuses map[string]telemetry.DeviceProbeStatus
	if a.pinger != nil {
		statuses = a.pinger.GetAllStatuses()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"devices":     devices,
		"statuses":    statuses,
		"bind_errors": a.getBindErrors(),
	})
}

// handleDeviceCreate implements POST /api/v1/devices.
func (a *APIHandler) handleDeviceCreate(w http.ResponseWriter, r *http.Request) {
	var dev config.DeviceConfig
	r.Body = http.MaxBytesReader(w, r.Body, maxDeviceBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&dev); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}

	maxDevices := a.cfg.Runtime().Limits.MaxDevices
	out, err := a.mutateDevices(deviceTxnOptions{
		mutate: func(devices []config.DeviceConfig) ([]config.DeviceConfig, error) {
			for _, existing := range devices {
				if existing.ID == dev.ID {
					return nil, errDeviceExists
				}
			}
			// Mirror the config validator so the API returns a precise 409
			// instead of a generic validation error.
			if maxDevices > 0 && len(devices) >= maxDevices {
				return nil, fmt.Errorf("%w: max_devices=%d", errDeviceLimit, maxDevices)
			}
			return append(devices, dev), nil
		},
		rollbackOn: func(bindErrs map[string]string, reloadErr error) bool {
			return bindErrs[dev.ID] != "" || reloadErr != nil
		},
		sweepBeforeCheck: true,
	})
	if err != nil {
		slog.Error("failed to add device", "device_id", dev.ID, "err", err)
		a.recordAudit(r, "device_add", dev.ID, "error")
		writeDeviceTransactionError(w, err)
		return
	}
	if out.reloadErr != nil {
		// Keep internal listener details in the log: the client only sees
		// the per-device bind errors published by the Mode 1 manager.
		slog.Error("failed to reload Mode 1 listeners after device add", "device_id", dev.ID, "err", out.reloadErr)
	}

	if out.rolledBack {
		if out.rollbackErr != nil {
			slog.Error("failed to roll back device add after activation failure", "device_id", dev.ID, "err", out.rollbackErr)
		}
		a.recordAudit(r, "device_add", dev.ID, "rolled_back")
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok":          false,
			"error":       "device activation failed; change rolled back",
			"device":      dev,
			"bind_error":  out.bindErrs[dev.ID],
			"bind_errors": out.bindErrs,
		})
		return
	}

	a.recordAudit(r, "device_add", dev.ID, "success")
	writeJSON(w, http.StatusCreated, map[string]any{
		"ok":          true,
		"device":      dev,
		"bind_error":  "",
		"bind_errors": out.bindErrs,
	})
}

// deviceIDPattern accepts URL-safe device IDs: no slash, no percent escapes,
// lowercase slug, bounded to the same 64-byte ceiling as the config validator
// (internal/config config.deviceIDPattern).
var deviceIDPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

func validDeviceID(id string) bool {
	return deviceIDPattern.MatchString(id)
}

// handleDeviceRouteFallback answers unmatched methods/paths under
// /api/v1/devices/ with a JSON error and an Allow header, never a static asset.
func (a *APIHandler) handleDeviceRouteFallback(w http.ResponseWriter, r *http.Request) {
	path := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/devices/"), "/")
	parts := strings.Split(path, "/")
	switch {
	case len(parts) == 1 && parts[0] != "":
		w.Header().Set("Allow", "PUT, DELETE")
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
	case len(parts) == 2 && parts[1] == "test":
		w.Header().Set("Allow", "POST")
		writeError(w, http.StatusMethodNotAllowed, "Method not allowed")
	default:
		writeError(w, http.StatusNotFound, "Not found")
	}
}

func (a *APIHandler) handleDeviceTest(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validDeviceID(id) {
		writeError(w, http.StatusBadRequest, "Invalid device ID")
		return
	}
	dev, found := a.findDevice(id)
	if !found {
		writeError(w, http.StatusNotFound, "Device not found")
		return
	}
	if a.pinger == nil {
		writeError(w, http.StatusBadRequest, "Latency pinger disabled")
		return
	}
	status, err := a.pinger.ProbeDeviceNow(dev)
	if err != nil {
		switch {
		case errors.Is(err, telemetry.ErrProbeBusy):
			w.Header().Set("Retry-After", "1")
			writeJSON(w, http.StatusTooManyRequests, map[string]any{
				"error":               "Probe scheduler is busy. Retry shortly.",
				"retry_after_seconds": 1,
			})
		case errors.Is(err, telemetry.ErrProbeStopped):
			writeError(w, http.StatusServiceUnavailable, "Probe scheduler is shutting down")
		default:
			writeError(w, http.StatusInternalServerError, "Probe failed")
		}
		return
	}
	writeJSON(w, http.StatusOK, status)
}

func (a *APIHandler) handleDeviceUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validDeviceID(id) {
		writeError(w, http.StatusBadRequest, "Invalid device ID")
		return
	}

	var dev config.DeviceConfig
	r.Body = http.MaxBytesReader(w, r.Body, maxDeviceBodyBytes)
	if err := json.NewDecoder(r.Body).Decode(&dev); err != nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON payload")
		return
	}
	if dev.ID == "" {
		dev.ID = id
	}
	if dev.ID != id {
		writeError(w, http.StatusBadRequest, "device ID cannot be changed")
		return
	}

	out, err := a.mutateDevices(deviceTxnOptions{
		mutate: func(devices []config.DeviceConfig) ([]config.DeviceConfig, error) {
			for i := range devices {
				if devices[i].ID == id {
					devices[i] = dev
					return devices, nil
				}
			}
			return nil, errDeviceNotFound
		},
		rollbackOn: func(bindErrs map[string]string, reloadErr error) bool {
			return bindErrs[dev.ID] != "" || reloadErr != nil
		},
		sweepBeforeCheck: true,
	})
	if err != nil {
		slog.Error("failed to update device", "device_id", id, "err", err)
		a.recordAudit(r, "device_update", id, "error")
		writeDeviceTransactionError(w, err)
		return
	}
	if out.reloadErr != nil {
		// Keep internal listener details in the log: the client only sees
		// the per-device bind errors published by the Mode 1 manager.
		slog.Error("failed to reload Mode 1 listeners after device update", "device_id", dev.ID, "err", out.reloadErr)
	}

	if out.rolledBack {
		if out.rollbackErr != nil {
			slog.Error("failed to roll back device update after activation failure", "device_id", dev.ID, "err", out.rollbackErr)
		}
		a.recordAudit(r, "device_update", dev.ID, "rolled_back")
		writeJSON(w, http.StatusConflict, map[string]any{
			"ok":          false,
			"error":       "device activation failed; change rolled back",
			"device":      dev,
			"bind_error":  out.bindErrs[dev.ID],
			"bind_errors": out.bindErrs,
		})
		return
	}

	a.recordAudit(r, "device_update", dev.ID, "success")
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"device":      dev,
		"bind_error":  "",
		"bind_errors": out.bindErrs,
	})
}

func (a *APIHandler) handleDeviceDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validDeviceID(id) {
		writeError(w, http.StatusBadRequest, "Invalid device ID")
		return
	}

	out, err := a.mutateDevices(deviceTxnOptions{
		mutate: func(devices []config.DeviceConfig) ([]config.DeviceConfig, error) {
			for i := range devices {
				if devices[i].ID == id {
					return append(devices[:i], devices[i+1:]...), nil
				}
			}
			return nil, errDeviceNotFound
		},
		rollbackOn: func(_ map[string]string, reloadErr error) bool {
			return reloadErr != nil
		},
	})
	if err != nil {
		slog.Error("failed to delete device", "device_id", id, "err", err)
		a.recordAudit(r, "device_delete", id, "error")
		writeDeviceTransactionError(w, err)
		return
	}

	if out.rolledBack {
		if out.rollbackErr != nil {
			slog.Error("failed to roll back device delete after activation failure", "device_id", id, "err", out.rollbackErr)
		}
		// Log the internal detail; never echo it to the client.
		slog.Error("device delete activation failed", "device_id", id, "err", out.reloadErr)
		a.recordAudit(r, "device_delete", id, "rolled_back")
		writeError(w, http.StatusInternalServerError, "device delete activation failed; change rolled back")
		return
	}

	a.recordAudit(r, "device_delete", id, "success")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// deviceTxnOptions parameterizes one serialized device transaction.
type deviceTxnOptions struct {
	// mutate edits the candidate device list. It runs under the config lock
	// inside ApplyDeviceTransaction, so it must not call back into cfg.
	mutate func([]config.DeviceConfig) ([]config.DeviceConfig, error)
	// rollbackOn decides whether a post-persist activation failure must be
	// rolled back, given the per-device bind errors and the Mode 1 reload error.
	rollbackOn func(bindErrs map[string]string, reloadErr error) bool
	// sweepBeforeCheck keeps the add/update ordering: one probe sweep runs
	// right after the reload attempt, before rollback is decided. Delete sweeps
	// only after a successful activation.
	sweepBeforeCheck bool
}

// deviceTxnResult reports what one serialized device transaction observed.
type deviceTxnResult struct {
	bindErrs    map[string]string
	reloadErr   error
	rollbackErr error
	rolledBack  bool
}

// mutateDevices runs one device transaction as a single serialized unit:
// snapshot -> mutate -> validate -> persist -> activate -> rollback.
// ApplyDeviceTransaction already validates and persists under the config lock;
// deviceMu additionally serializes the whole sequence so two concurrent admin
// mutations cannot clobber each other between persist and rollback (F33/F55).
// A non-nil error means the mutation was rejected before persistence.
func (a *APIHandler) mutateDevices(opts deviceTxnOptions) (deviceTxnResult, error) {
	a.deviceMu.Lock()
	defer a.deviceMu.Unlock()

	var res deviceTxnResult
	before := a.cfg.GetDevices()
	if err := a.cfg.ApplyDeviceTransaction(opts.mutate); err != nil {
		return res, err
	}

	res.reloadErr = a.reloadMode1()
	if opts.sweepBeforeCheck && a.pinger != nil {
		a.pinger.TriggerSweep()
	}
	res.bindErrs = a.getBindErrors()
	if opts.rollbackOn(res.bindErrs, res.reloadErr) {
		res.rolledBack = true
		res.rollbackErr = a.rollbackDevices(before)
	} else if !opts.sweepBeforeCheck && a.pinger != nil {
		a.pinger.TriggerSweep()
	}
	return res, nil
}

// reloadMode1 applies the current in-memory device list to the live listeners.
func (a *APIHandler) reloadMode1() error {
	if a.mode1Reloader == nil {
		return nil
	}
	return a.mode1Reloader(a.cfg.GetDevices())
}

// rollbackDevices restores a pre-mutation device snapshot (memory + disk) and
// reapplies it to the live listeners. Used when activation fails after a
// successful persist, so the API never reports success for a device that is
// not actually listening.
func (a *APIHandler) rollbackDevices(before []config.DeviceConfig) error {
	snapshot := append([]config.DeviceConfig(nil), before...)
	err := a.cfg.ApplyDeviceTransaction(func([]config.DeviceConfig) ([]config.DeviceConfig, error) {
		return snapshot, nil
	})
	if err != nil {
		return err
	}
	if a.pinger != nil {
		a.pinger.TriggerSweep()
	}
	return a.reloadMode1()
}

func (a *APIHandler) findDevice(id string) (config.DeviceConfig, bool) {
	for _, dev := range a.cfg.GetDevices() {
		if dev.ID == id {
			return dev, true
		}
	}
	return config.DeviceConfig{}, false
}

var (
	errDeviceExists   = errors.New("device ID already exists")
	errDeviceNotFound = errors.New("device not found")
	errDeviceLimit    = errors.New("device limit reached")
)

func writeDeviceTransactionError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, config.ErrPersistence):
		writeError(w, http.StatusInternalServerError, "Failed to persist target configuration")
	case errors.Is(err, errDeviceExists):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, errDeviceNotFound):
		writeError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errDeviceLimit):
		writeError(w, http.StatusConflict, err.Error())
	case errors.Is(err, config.ErrConflict):
		writeError(w, http.StatusConflict, err.Error())
	default:
		writeError(w, http.StatusBadRequest, err.Error())
	}
}
