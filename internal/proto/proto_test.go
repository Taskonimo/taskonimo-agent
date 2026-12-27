package proto

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestExamples: every example the server is tested with is read without an unknown field and written
// back as it was.
func TestExamples(t *testing.T) {
	types := map[string]any{
		"connect-request": ConnectRequest{}, "connect-answer": ConnectAnswer{},
		"poll-request": PollRequest{}, "poll-answer-pending": PollAnswer{}, "poll-answer-approved": PollAnswer{},
		"sync-request": SyncRequest{}, "sync-answer": SyncAnswer{}, "claim-request": ClaimRequest{}, "claim-answer": ClaimAnswer{},
		"progress-request": ProgressRequest{}, "progress-answer": ProgressAnswer{},
		"finish-request-waiting": FinishRequest{}, "finish-request-ready": FinishRequest{}, "finish-request-failed": FinishRequest{},
		"finish-request-later": FinishRequest{}, "finish-request-back": FinishRequest{},
		"finish-answer": FinishAnswer{}, "error-answer": ErrorAnswer{},
	}
	files, err := filepath.Glob("testdata/*.json")
	if err != nil || len(files) != len(types) {
		t.Errorf("%d examples for %d messages, %v", len(files), len(types), err)
	}
	for _, file := range files {
		name := strings.TrimSuffix(filepath.Base(file), ".json")
		zero, ok := types[name]
		if !ok {
			t.Errorf("%s: no such message", name)
			continue
		}
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		value := reflect.New(reflect.TypeOf(zero)).Interface()
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(value); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		again, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		var got, want any
		if json.Unmarshal(again, &got) != nil || json.Unmarshal(raw, &want) != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s: written back as %s", name, again)
		}
	}
}

// TestNoDependencies: people install this on their own computers; it stays small enough to read.
func TestNoDependencies(t *testing.T) {
	mod, err := os.ReadFile("../../go.mod")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(mod), "require") {
		t.Error("go.mod has a dependency; the helper uses the standard library only")
	}
}
