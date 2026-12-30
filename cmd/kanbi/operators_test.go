package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/carlotran4/kanbi/internal/storage"
)

func TestOperatorsCLIConfigurationAndFollowups(t *testing.T) {
	run, store := setupCLI(t)
	cwd := t.TempDir()
	raw := captureStdout(t, func() error {
		return run("operators", "create", "--name", "Intake", "--harness", "pi", "--cwd", cwd, "--instructions", "first", "--schedule", "15m", "--timezone", "UTC", "--fresh-each-wake")
	})
	var o storage.Operator
	if e := json.Unmarshal([]byte(raw), &o); e != nil {
		t.Fatal(e)
	}
	id := strconv.FormatInt(o.ID, 10)
	path := filepath.Join(filepath.Dir(os.Getenv("KANBI_CONFIG")), "operators", id, "instructions.md")
	if e := os.WriteFile(path, []byte("direct edit"), 0600); e != nil {
		t.Fatal(e)
	}
	captureStdout(t, func() error { return run("operators", "edit", id, "--name", "Intake revised") })
	for _, enabled := range []bool{true, false} {
		if !enabled {
			captureStdout(t, func() error { return run("operators", "edit", id, "--fresh-each-wake=false") })
		}
		list := captureStdout(t, func() error { return run("operators", "list") })
		var rows []map[string]any
		if err := json.Unmarshal([]byte(list), &rows); err != nil || len(rows) != 1 || rows[0]["fresh_each_wake"] != enabled {
			t.Fatal(list, err)
		}
	}
	b, e := os.ReadFile(path)
	if e != nil || string(b) != "direct edit" {
		t.Fatal(string(b), e)
	}
	if e = run("operators", "edit", id, "--harness", "codex"); e == nil {
		t.Fatal("immutable harness changed")
	}
	raw = captureStdout(t, func() error {
		return run("operators", "wakeups", "create", id, "--at", time.Now().Add(time.Hour).UTC().Format(time.RFC3339), "--prompt", "follow up exactly")
	})
	var result map[string]int64
	if e = json.Unmarshal([]byte(raw), &result); e != nil {
		t.Fatal(e)
	}
	if e = run("operators", "pause", id); e != nil {
		t.Fatal(e)
	}
	raw = captureStdout(t, func() error { return run("operators", "wakeups", "list", id) })
	if !strings.Contains(raw, "follow up exactly") {
		t.Fatal(raw)
	}
	if e = run("operators", "wakeups", "cancel", strconv.FormatInt(result["id"], 10)); e != nil {
		t.Fatal(e)
	}
	if e = run("operators", "resume", id); e != nil {
		t.Fatal(e)
	}
	if e = run("operators", "delete", id); e != nil {
		t.Fatal(e)
	}
	if _, e = os.Stat(path); e != nil {
		t.Fatal("instructions deleted", e)
	}
	ops, e := store().Operators(context.Background())
	if e != nil || len(ops) != 0 {
		t.Fatal(ops, e)
	}
}

func TestOperatorTriggerCLI(t *testing.T) {
	run, open := setupCLI(t)
	create := func(name string) string {
		raw := captureStdout(t, func() error {
			return run("operators", "create", "--name", name, "--harness", "pi", "--cwd", t.TempDir())
		})
		var op storage.Operator
		if err := json.Unmarshal([]byte(raw), &op); err != nil {
			t.Fatal(err)
		}
		return strconv.FormatInt(op.ID, 10)
	}
	id := create("Intake")
	submit := func(target, status string) int64 {
		raw := captureStdout(t, func() error {
			return run("operators", "trigger", target, "--event-id", "mail:42", "--prompt", "New mail")
		})
		var got storage.OperatorTriggerResult
		if err := json.Unmarshal([]byte(raw), &got); err != nil || got.Status != status || got.WakeID <= 0 || strconv.FormatInt(got.OperatorID, 10) != id || strings.Contains(raw, "New mail") {
			t.Fatal(raw, err)
		}
		return got.WakeID
	}
	first := submit("intake", "queued")
	if submit("operator:"+id, "duplicate") != first || submit(id, "duplicate") != first {
		t.Fatal("unstable wake ID")
	}
	for _, args := range [][]string{
		{"--prompt", "missing key"}, {"--event-id", "bad key", "--prompt", "summary"}, {"--event-id", strings.Repeat("a", 201), "--prompt", "summary"},
		{"--event-id", "mail:42", "--prompt", "changed"}, {"--event-id", "new"}, {"--event-id", "new", "--prompt", "  "},
		{"--event-id", "new", "--prompt", "ok", "--stdin"}, {"--event-id", "new", "--prompt", "\x1b[31m"}, {"--event-id", "new", "--prompt", "x", "extra"},
	} {
		if err := run(append([]string{"operators", "trigger", id}, args...)...); err == nil {
			t.Fatal(args)
		}
	}
	s := open()
	if err := triggerOperator(t.Context(), s, []string{id, "--event-id", "large", "--stdin"}, strings.NewReader(strings.Repeat("x", storage.MaxEventPromptBytes+1))); err == nil {
		t.Fatal("oversize stdin")
	}
	if _, ok, err := s.OperatorSession(t.Context(), 1); ok || err != nil {
		t.Fatal("launched offline", err)
	}
	if err := run("operators", "wakeups", "cancel", strconv.FormatInt(first, 10)); err != nil {
		t.Fatal(err)
	}
	if submit(id, "duplicate") != first {
		t.Fatal("revived cancelled wake")
	}
	second := create("INTAKE")
	if err := run("operators", "trigger", "intake", "--event-id", "a", "--prompt", "x"); err == nil {
		t.Fatal("ambiguous name")
	}
	if err := run("operators", "delete", id); err != nil {
		t.Fatal(err)
	}
	if err := run("operators", "trigger", id, "--event-id", "mail:42", "--prompt", "New mail"); err == nil {
		t.Fatal("retired address")
	}
	id = second
	if submit(id, "queued") == first {
		t.Fatal("key not scoped by Operator")
	}
}
