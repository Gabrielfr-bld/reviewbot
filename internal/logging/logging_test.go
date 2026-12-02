package logging

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestNew(t *testing.T) {
	var buf bytes.Buffer
	log := New(&buf, "json", "warn")
	log.Info("hidden")
	log.Warn("shown", "pr", 7)
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatalf("want one JSON record, got %q", buf.String())
	}
	if rec["msg"] != "shown" || rec["pr"] != float64(7) {
		t.Errorf("record = %v", rec)
	}

	buf.Reset()
	New(&buf, "text", "nonsense").Info("hello")
	if !strings.Contains(buf.String(), "msg=hello") {
		t.Errorf("text output = %q", buf.String())
	}
	if New(&buf, "text", "debug").Enabled(context.Background(), -4) != true {
		t.Error("debug level not enabled")
	}
}
