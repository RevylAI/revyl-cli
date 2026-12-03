package devicesession

// The methods in this file let packages that test code built on a manager
// arrange and inspect its in-memory state. They persist nothing, arm no idle
// timer and call no backend.

// SeedSessionsForTest adds sessions at their map keys and sets the active index.
func (m *DeviceSessionManager) SeedSessionsForTest(active int, sessions map[int]*DeviceSession) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for index, session := range sessions {
		m.sessions[index] = session
		if index >= m.nextIndex {
			m.nextIndex = index + 1
		}
	}
	m.activeIndex = active
}

// SeedScreenAnchorForTest records a screenshot anchor for the session at index.
func (m *DeviceSessionManager) SeedScreenAnchorForTest(index int, token, runtimeScreenToken, sessionID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.screenAnchors[index] = &screenAnchorState{Token: token, RuntimeScreenToken: runtimeScreenToken, SessionID: sessionID}
}

// IdleTimerStateForTest reports how many idle timers are armed and whether
// idle enforcement is disabled for the session at index.
func (m *DeviceSessionManager) IdleTimerStateForTest(index int) (armedTimers int, disabled bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.idleTimers), m.idleTimerDisabled[index]
}

// StopIdleTimersForTest stops every armed idle timer without disabling idle
// enforcement.
func (m *DeviceSessionManager) StopIdleTimersForTest() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, timer := range m.idleTimers {
		timer.Stop()
	}
}
