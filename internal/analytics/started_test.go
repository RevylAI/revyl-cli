package analytics

import (
	"os"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func TestMain(m *testing.M) {
	if IsTelemetryHelper() {
		RunTelemetryHelper(os.Stdin)
		return
	}
	os.Exit(m.Run())
}

func TestStartedEventIsHandedOffBeforeCommandBodyRuns(t *testing.T) {
	flushes := make(chan TelemetryPayload, 4)
	recorder := authenticatedTestRecorder(func(payload TelemetryPayload) { flushes <- payload })

	run := recorder.StartCommand(&cobra.Command{Use: "upload"}, nil)

	started := receivePayload(t, flushes)
	if len(started.Events) != 1 || started.Events[0].Event != CliCommandStartedEvent {
		t.Fatalf("payload before the command body = %+v, want only the started event", started.Events)
	}
	if started.Events[0].Properties["sent_at_start"] != true {
		t.Fatalf("sent_at_start = %v, want true", started.Events[0].Properties["sent_at_start"])
	}

	run.Complete(nil)
	run.Flush()

	terminal := receivePayload(t, flushes)
	if len(terminal.Events) != 1 || terminal.Events[0].Event != CliCommandCompletedEvent {
		t.Fatalf("terminal payload = %+v, want only the completed event", terminal.Events)
	}
	if _, exists := terminal.Events[0].Properties["sent_at_start"]; exists {
		t.Fatal("sent_at_start leaked onto the terminal event")
	}
	if started.Events[0].Properties["command_id"] != terminal.Events[0].Properties["command_id"] {
		t.Fatal("started and terminal events do not share one command_id")
	}
}

func TestStartedEventWaitsForTerminalFlushWithoutCredentials(t *testing.T) {
	var payloads []TelemetryPayload
	recorder := testRecorder()
	recorder.flush = func(payload TelemetryPayload) { payloads = append(payloads, payload) }

	run := recorder.StartCommand(&cobra.Command{Use: "login"}, nil)
	if len(payloads) != 0 {
		t.Fatalf("flushed %d payloads before the command finished, want 0", len(payloads))
	}
	run.Complete(nil)
	run.Flush()

	if len(payloads) != 1 || len(payloads[0].Events) != 2 {
		t.Fatalf("payloads = %+v, want one payload with started and completed", payloads)
	}
	if _, exists := payloads[0].Events[0].Properties["sent_at_start"]; exists {
		t.Fatal("a started event sent at exit must not claim sent_at_start")
	}
}

func authenticatedTestRecorder(flush func(TelemetryPayload)) *Recorder {
	recorder := testRecorder()
	recorder.flush = flush
	recorder.sendStartedAtStart = true
	return recorder
}

func receivePayload(t *testing.T, payloads <-chan TelemetryPayload) TelemetryPayload {
	t.Helper()
	select {
	case payload := <-payloads:
		return payload
	case <-time.After(5 * time.Second):
		t.Fatal("no payload flushed")
		return TelemetryPayload{}
	}
}
