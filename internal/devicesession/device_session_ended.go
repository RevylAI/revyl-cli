package devicesession

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/revyl/cli/internal/api"
)

type EndedSession struct {
	Index              int                `json:"index"`
	SessionID          string             `json:"session_id"`
	WorkflowRunID      string             `json:"workflow_run_id,omitempty"`
	Platform           string             `json:"platform"`
	EndedAt            time.Time          `json:"ended_at"`
	Reason             EndedSessionReason `json:"reason"`
	IdleTimeoutSeconds int                `json:"idle_timeout_seconds,omitempty"`
	FailureReason      string             `json:"failure_reason,omitempty"`
}

type EndedSessionReason string

const (
	EndedSessionIdleTimeout EndedSessionReason = "idle_timeout"
	EndedSessionStopped     EndedSessionReason = "stopped"
	EndedSessionCancelled   EndedSessionReason = "cancelled"
	EndedSessionFailed      EndedSessionReason = "failed"
	EndedSessionTimedOut    EndedSessionReason = "timed_out"
	EndedSessionUnknown     EndedSessionReason = "unknown"
)

const (
	endedSessionRetention = 24 * time.Hour
	endedSessionLimit     = 10
)

// endedSessionFromPrune builds the record for a session the backend confirmed
// ended. detail is nil when the backend no longer knows the session at all.
// The idle timeout is only taken from the backend's record of the session, so
// a locally guessed value is never reported as the one Revyl enforced.
func endedSessionFromPrune(session *DeviceSession, detail *api.DeviceSessionDetail, now time.Time) *EndedSession {
	ended := &EndedSession{
		Index:         session.Index,
		SessionID:     session.SessionID,
		WorkflowRunID: session.WorkflowRunID,
		Platform:      session.Platform,
		EndedAt:       now,
		Reason:        EndedSessionUnknown,
	}
	if detail == nil {
		return ended
	}
	if detail.EndedAt != nil {
		if endedAt, err := time.Parse(time.RFC3339Nano, *detail.EndedAt); err == nil {
			ended.EndedAt = endedAt
		}
	}
	idleTimeout := backendIdleTimeout(detail)
	ended.IdleTimeoutSeconds = int(idleTimeout / time.Second)

	ended.FailureReason = webFailureReason(detail)
	status := strings.ToLower(detail.Status)
	errorMessage := ""
	if detail.ErrorMessage != nil {
		errorMessage = strings.ToLower(*detail.ErrorMessage)
	}
	_, stopRequested := detail.SourceMetadata["stop_request"]
	switch {
	case detail.EndReason != nil && *detail.EndReason == "idle_timeout":
		ended.Reason = EndedSessionIdleTimeout
	case status == "failed":
		ended.Reason = EndedSessionFailed
	case strings.Contains(errorMessage, "idle"), status == "timeout" && strings.HasPrefix(errorMessage, idleTimeoutErrorPrefix):
		ended.Reason = EndedSessionIdleTimeout
	case status == "cancelled":
		ended.Reason = EndedSessionCancelled
	case stopRequested:
		ended.Reason = EndedSessionStopped
	case status == "timeout":
		ended.Reason = EndedSessionTimedOut
	case idleTimeout > 0 && !session.LastActivity.IsZero() && ended.EndedAt.Sub(session.LastActivity) >= idleTimeout:
		ended.Reason = EndedSessionIdleTimeout
	}
	return ended
}

// idleTimeoutErrorPrefix starts the error a worker records when it ends a
// session for inactivity; backends that predate end_reason expose only that.
const idleTimeoutErrorPrefix = "no activity for"

// backendIdleTimeout is the idle timeout the backend recorded for a session,
// or 0 when it recorded none.
func backendIdleTimeout(detail *api.DeviceSessionDetail) time.Duration {
	if seconds, ok := detail.SourceMetadata["idle_timeout_seconds"].(float64); ok && seconds > 0 {
		return time.Duration(seconds) * time.Second
	}
	return 0
}

func locallyEndedSession(session *DeviceSession, index int, reason EndedSessionReason) *EndedSession {
	ended := &EndedSession{
		Index:         index,
		SessionID:     session.SessionID,
		WorkflowRunID: session.WorkflowRunID,
		Platform:      session.Platform,
		EndedAt:       time.Now(),
		Reason:        reason,
	}
	if reason == EndedSessionIdleTimeout {
		ended.IdleTimeoutSeconds = int(session.IdleTimeout / time.Second)
	}
	return ended
}

func (e *EndedSession) describe(now time.Time) string {
	return fmt.Sprintf("session %d (%s %s) %s", e.Index, e.Platform, shortPrefix(e.identity(), 8), e.endedPhrase(now))
}

func (e *EndedSession) identity() string {
	if e.SessionID != "" {
		return e.SessionID
	}
	return e.WorkflowRunID
}

func (e *EndedSession) endedPhrase(now time.Time) string {
	why := ""
	switch e.Reason {
	case EndedSessionIdleTimeout:
		why = " (idle timeout)"
		if e.IdleTimeoutSeconds > 0 {
			why = fmt.Sprintf(" after %ds without device activity (idle timeout)", e.IdleTimeoutSeconds)
		}
	case EndedSessionStopped:
		why = " because a stop was requested"
	case EndedSessionCancelled:
		why = " because it was cancelled"
	case EndedSessionFailed:
		why = " because it failed on the device worker"
		if e.FailureReason != "" {
			why = " because it failed: " + e.FailureReason
		}
	case EndedSessionTimedOut:
		why = " because it timed out"
	}
	return fmt.Sprintf("ended %s ago%s", FormatAge(now.Sub(e.EndedAt)), why)
}

func FormatAge(age time.Duration) string {
	switch {
	case age < time.Minute:
		return fmt.Sprintf("%ds", max(0, int(age.Seconds())))
	case age < time.Hour:
		return fmt.Sprintf("%dm", int(age.Minutes()))
	case age < 48*time.Hour:
		return fmt.Sprintf("%dh", int(age.Hours()))
	default:
		return fmt.Sprintf("%dd", int(age.Hours()/24))
	}
}

func mergeEndedSessions(existing, added []*EndedSession, now time.Time) []*EndedSession {
	byIdentity := make(map[string]*EndedSession, len(existing)+len(added))
	for _, ended := range append(append([]*EndedSession(nil), existing...), added...) {
		if ended == nil || ended.identity() == "" || now.Sub(ended.EndedAt) > endedSessionRetention {
			continue
		}
		if previous, ok := byIdentity[ended.identity()]; ok && previous.EndedAt.After(ended.EndedAt) {
			continue
		}
		byIdentity[ended.identity()] = ended
	}
	merged := make([]*EndedSession, 0, len(byIdentity))
	for _, ended := range byIdentity {
		merged = append(merged, ended)
	}
	sort.Slice(merged, func(i, j int) bool {
		return merged[i].EndedAt.After(merged[j].EndedAt)
	})
	if len(merged) > endedSessionLimit {
		merged = merged[:endedSessionLimit]
	}
	return merged
}

func (m *DeviceSessionManager) EndedSessionAtIndex(index int) (EndedSession, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	ended := m.endedSessionAtIndexLocked(index)
	if ended == nil {
		return EndedSession{}, false
	}
	return *ended, true
}

func (m *DeviceSessionManager) endedSessionAtIndexLocked(index int) *EndedSession {
	for _, ended := range m.endedSessions {
		if ended.Index == index {
			return ended
		}
	}
	return nil
}

func (m *DeviceSessionManager) endedSessionGuidance(ended *EndedSession) string {
	start := m.nextStep(nextStepStartSession)
	if ended.Platform == "ios" || ended.Platform == "android" {
		start = fmt.Sprintf(m.nextStep(nextStepStartPlatformSession), ended.Platform)
	}
	return fmt.Sprintf("%s. %s", capitalizeFirst(ended.describe(time.Now())), start)
}

func capitalizeFirst(text string) string {
	if text == "" {
		return text
	}
	return strings.ToUpper(text[:1]) + text[1:]
}
