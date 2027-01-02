package plugin

import (
	"context"
	"encoding/json"
	"log"
	"strings"
	"testing"
)

// Every plugin serves what it logged, unless its author serves something else there.
func TestLogsHandler(t *testing.T) {
	p := testPlugin(t, "harbour")
	p.ensureLogsHandler()
	log.Print("harbour: the tide table is 3 days old")
	raw, err := p.handleFns["harbour.logs.read"](context.Background(), []byte(`{"contains":"TIDE TABLE"}`))
	var got struct{ Lines []string }
	if err != nil || json.Unmarshal(raw, &got) != nil || len(got.Lines) != 1 || !strings.Contains(got.Lines[0], "3 days old") {
		t.Errorf("read %s, %v", raw, err)
	}
	own := testPlugin(t, "yard")
	own.Handle("yard.logs.read", func(context.Context, []byte) ([]byte, error) { return []byte("own"), nil })
	own.ensureLogsHandler()
	if raw, _ := own.handleFns["yard.logs.read"](context.Background(), nil); string(raw) != "own" {
		t.Errorf("the author's own handler was replaced: %s", raw)
	}
}
