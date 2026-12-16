package tracker

import (
	"errors"
	"fmt"
	"sync"
	"time"
)

// Default health thresholds.
const (
	DefaultUnhealthyThreshold = 3
	DefaultAlertCooldown      = 6 * time.Hour
)

// State describes the current operational state of the tracker.
type State string

const (
	StateStarting  State = "starting"
	StateOK        State = "ok"
	StateDegraded  State = "degraded"
	StateUnhealthy State = "unhealthy"
)

// Health is a point-in-time snapshot of the tracker's health, serialized by
// the HTTP server so PAD can detect failures and send alert emails.
type Health struct {
	Status              State      `json:"status"`
	Healthy             bool       `json:"healthy"`
	AlertNeeded         bool       `json:"alert_needed"`
	AlertReason         string     `json:"alert_reason,omitempty"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	LastCycleAt         *time.Time `json:"last_cycle_at,omitempty"`
	LastSuccessAt       *time.Time `json:"last_success_at,omitempty"`
	LastErrorAt         *time.Time `json:"last_error_at,omitempty"`
	LastError           string     `json:"last_error,omitempty"`
	LastErrorURL        string     `json:"last_error_url,omitempty"`
	LastErrorTitle      string     `json:"last_error_title,omitempty"`
	LastErrorScreenshot string     `json:"last_error_screenshot,omitempty"`
	AlertAckedAt        *time.Time `json:"alert_acked_at,omitempty"`
}

// diagnosticError is implemented by portal errors that carry browser context.
type diagnosticError interface {
	error
	ErrorDiagnostic() (url, title, screenshot string)
}

// authError is implemented by errors caused by rejected credentials.
type authError interface {
	error
	IsAuthError() bool
}

func extractDiagnostic(err error) (url, title, screenshot string) {
	if d, ok := errors.AsType[diagnosticError](err); ok {
		return d.ErrorDiagnostic()
	}
	return "", "", ""
}

func isAuthError(err error) bool {
	a, ok := errors.AsType[authError](err)
	return ok && a.IsAuthError()
}

// HealthMonitor tracks cycle outcomes and computes Health snapshots safely
// across goroutines.
type HealthMonitor struct {
	mu                 sync.Mutex
	unhealthyThreshold int
	alertCooldown      time.Duration
	now                func() time.Time

	started             bool
	consecutiveFailures int
	lastFailureWasAuth  bool
	lastCycleAt         *time.Time
	lastSuccessAt       *time.Time
	lastErrorAt         *time.Time
	lastError           string
	lastErrorURL        string
	lastErrorTitle      string
	lastErrorScreenshot string
	alertAckedAt        *time.Time
}

// NewHealthMonitor returns a monitor that marks the tracker unhealthy after
// unhealthyThreshold consecutive failed cycles (or immediately on an
// authentication error) and re-raises AlertNeeded after alertCooldown.
func NewHealthMonitor(unhealthyThreshold int, alertCooldown time.Duration) *HealthMonitor {
	if unhealthyThreshold <= 0 {
		unhealthyThreshold = DefaultUnhealthyThreshold
	}
	if alertCooldown <= 0 {
		alertCooldown = DefaultAlertCooldown
	}
	return &HealthMonitor{
		unhealthyThreshold: unhealthyThreshold,
		alertCooldown:      alertCooldown,
		now:                time.Now,
	}
}

// RecordSuccess marks a cycle as completely successful and resets failure and
// alert acknowledgement state.
func (m *HealthMonitor) RecordSuccess() {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	m.started = true
	m.consecutiveFailures = 0
	m.lastFailureWasAuth = false
	m.lastCycleAt = &now
	m.lastSuccessAt = &now
	m.lastErrorAt = nil
	m.lastError = ""
	m.lastErrorURL = ""
	m.lastErrorTitle = ""
	m.lastErrorScreenshot = ""
	m.alertAckedAt = nil
}

// RecordFailure records a failed cycle (or a cycle where orders failed) and
// extracts any diagnostic details attached to err.
func (m *HealthMonitor) RecordFailure(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	url, title, shot := extractDiagnostic(err)
	auth := isAuthError(err)

	m.started = true
	m.consecutiveFailures++
	// Clear an existing ack if the failure escalated to an auth error.
	if auth && !m.lastFailureWasAuth {
		m.alertAckedAt = nil
	}
	m.lastFailureWasAuth = auth
	m.lastCycleAt = &now
	m.lastErrorAt = &now
	m.lastError = err.Error()
	m.lastErrorURL = url
	m.lastErrorTitle = title
	m.lastErrorScreenshot = shot
}

// AckAlert marks the current unhealthy state as alerted by PAD, suppressing
// AlertNeeded until alertCooldown elapses or the tracker recovers.
func (m *HealthMonitor) AckAlert() Health {
	m.mu.Lock()
	defer m.mu.Unlock()

	now := m.now()
	m.alertAckedAt = &now
	return m.snapshotLocked(now)
}

// Health returns the current health snapshot.
func (m *HealthMonitor) Health() Health {
	m.mu.Lock()
	defer m.mu.Unlock()

	return m.snapshotLocked(m.now())
}

func (m *HealthMonitor) snapshotLocked(now time.Time) Health {
	h := Health{
		ConsecutiveFailures: m.consecutiveFailures,
		LastCycleAt:         copyTime(m.lastCycleAt),
		LastSuccessAt:       copyTime(m.lastSuccessAt),
		LastErrorAt:         copyTime(m.lastErrorAt),
		LastError:           m.lastError,
		LastErrorURL:        m.lastErrorURL,
		LastErrorTitle:      m.lastErrorTitle,
		LastErrorScreenshot: m.lastErrorScreenshot,
		AlertAckedAt:        copyTime(m.alertAckedAt),
	}

	switch {
	case !m.started:
		h.Status = StateStarting
		h.Healthy = true
	case m.consecutiveFailures == 0:
		h.Status = StateOK
		h.Healthy = true
	case m.lastFailureWasAuth:
		h.Status = StateUnhealthy
		h.Healthy = false
		h.AlertReason = "authentication failed"
	case m.consecutiveFailures >= m.unhealthyThreshold:
		h.Status = StateUnhealthy
		h.Healthy = false
		h.AlertReason = fmt.Sprintf("%d consecutive failures", m.consecutiveFailures)
	default:
		h.Status = StateDegraded
		h.Healthy = true
	}

	if h.Status == StateUnhealthy {
		h.AlertNeeded = m.alertAckedAt == nil || now.Sub(*m.alertAckedAt) >= m.alertCooldown
	}
	return h
}

func copyTime(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	v := *t
	return &v
}
