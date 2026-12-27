package api

import (
	"net/http"
	"strconv"
	"sync/atomic"
)

// ComputerOperationsLeftHeader is set by the backend on responses to a command
// or file operation whose computer run is close to the most one run may take.
const ComputerOperationsLeftHeader = "X-Revyl-Computer-Operations-Left"

var (
	computerOperationsLeftWarner atomic.Pointer[func(operationsLeft int)]
	computerOperationsLeftWarned atomic.Bool
	computerOperationsLeftHeld   atomic.Pointer[atomic.Int64]
)

// SetComputerOperationsLeftWarner registers the function called the first time
// a response in this process reports that a computer run is close to its limit.
func SetComputerOperationsLeftWarner(warn func(operationsLeft int)) {
	computerOperationsLeftWarner.Store(&warn)
}

// HoldComputerOperationsLeftWarning keeps that warning until the returned
// release, which gives the last count reported since, so a command that takes
// several operations warns with what is left after the last.
func HoldComputerOperationsLeftWarning() (release func()) {
	held := &atomic.Int64{}
	held.Store(-1)
	computerOperationsLeftHeld.Store(held)
	return func() {
		computerOperationsLeftHeld.Store(nil)
		if operationsLeft := held.Load(); operationsLeft >= 0 {
			warnOnceOfComputerOperationsLeft(int(operationsLeft))
		}
	}
}

func warnOnceWhenComputerOperationsRunLow(resp *http.Response) {
	if resp == nil {
		return
	}
	operationsLeft, err := strconv.Atoi(resp.Header.Get(ComputerOperationsLeftHeader))
	if err != nil || operationsLeft < 0 {
		return
	}
	if held := computerOperationsLeftHeld.Load(); held != nil {
		held.Store(int64(operationsLeft))
		return
	}
	warnOnceOfComputerOperationsLeft(operationsLeft)
}

func warnOnceOfComputerOperationsLeft(operationsLeft int) {
	warn := computerOperationsLeftWarner.Load()
	if warn == nil || *warn == nil || !computerOperationsLeftWarned.CompareAndSwap(false, true) {
		return
	}
	(*warn)(operationsLeft)
}
