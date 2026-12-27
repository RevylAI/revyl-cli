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
)

// SetComputerOperationsLeftWarner registers the function called the first time
// a response in this process reports that a computer run is close to its limit.
func SetComputerOperationsLeftWarner(warn func(operationsLeft int)) {
	computerOperationsLeftWarner.Store(&warn)
}

func warnOnceWhenComputerOperationsRunLow(resp *http.Response) {
	if resp == nil {
		return
	}
	operationsLeft, err := strconv.Atoi(resp.Header.Get(ComputerOperationsLeftHeader))
	if err != nil || operationsLeft < 0 {
		return
	}
	warn := computerOperationsLeftWarner.Load()
	if warn == nil || *warn == nil || !computerOperationsLeftWarned.CompareAndSwap(false, true) {
		return
	}
	(*warn)(operationsLeft)
}
