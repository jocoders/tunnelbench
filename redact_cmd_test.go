package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"
)

func TestRedactCommand(t *testing.T) {
	dir := t.TempDir()
	rep := slowRun(t, 3)
	rep.Run.Host.Hostname = "gen-pl-prod-01"
	rep.Run.Labels = map[string]string{"worker": "sha256:7ddd0f3e9a1b2c3d4e5f", "exit": "nl-ams-3", "note": "after-tcp-tuning"}
	for i := range rep.Run.Parameters {
		switch rep.Run.Parameters[i].Name {
		case "proxy_host":
			rep.Run.Parameters[i].Value = "gw.acme-proxy.net"
		case "file_url":
			rep.Run.Parameters[i].Value = "https://cdn.files-acme.com:8443/bench/test-100MiB.bin?token=s3cr3tT0ken"
		case "results-dir":
			rep.Run.Parameters[i].Value = "/home/ops/acme-bench/results"
		}
	}
	rep.Target.ProxyHost = "gw.acme-proxy.net"
	rep.Target.FileURL = "https://cdn.files-acme.com:8443/bench/test-100MiB.bin?token=s3cr3tT0ken"
	rep.Preflight = &PreflightInfo{ProxyAddresses: []string{"203.0.113.77", "2a01:4f8:c17:abcd::1"}}
	rep.ErrorSamples["dial_refused"] = []string{"dial tcp 203.0.113.77:20000: connect: connection refused (gw.acme-proxy.net)"}
	start, end := rep.StartedAt, rep.FinishedAt
	root, before, after := diffScenario(t, start.Add(-time.Minute), end.Add(time.Minute))
	labels := &LabelSet{}
	labels.add("exit=nl-ams-3")
	static := collectStatic(staticOptions{Root: root, Role: "worker", Processes: []string{"gost"}, Labels: labels, PageSize: 4096, Now: start.Add(-time.Hour)})
	before.Labels = map[string]string{"exit": "nl-ams-3"}

	runPath := saveJSON(t, dir, "run.json", rep)
	files := []string{runPath, saveJSON(t, dir, "static.json", static), saveJSON(t, dir, "before.json", before), saveJSON(t, dir, "after.json", after)}
	buildReport(t, runPath, files[1:]...) // writes out.md from the same JSON
	files = append(files, filepath.Join(dir, "out.md"))
	originals := map[string][]byte{}
	for _, f := range files {
		originals[f], _ = os.ReadFile(f)
	}

	var stdout, stderr bytes.Buffer
	args := append([]string{"--keep-labels", "note", "--write-map"}, files...)
	if code := runRedact(args, &stdout, &stderr); code != exitPass {
		t.Fatalf("redact exit %d: %s\nSTDOUT:\n%s", code, stderr.String(), stdout.String())
	}
	secrets := []string{"gen-pl-prod-01", "gw.acme-proxy.net", "cdn.files-acme.com", "s3cr3tT0ken", "token=", "203.0.113.77", "2a01:4f8:c17:abcd::1",
		"7ddd0f3e9a1b2c3d4e5f", "nl-ams-3", "/home/ops", "acme-bench/results", "worker-nl-1", "docker-abc123", root}
	pub := map[string]string{}
	for _, f := range files {
		b, err := os.ReadFile(publicName(f))
		if err != nil {
			t.Fatalf("no public copy of %s: %v", f, err)
		}
		pub[filepath.Base(f)] = string(b)
		for _, s := range secrets {
			if strings.Contains(string(b), s) {
				t.Errorf("%s still contains %q", publicName(f), s)
			}
		}
		if now, _ := os.ReadFile(f); !bytes.Equal(now, originals[f]) {
			t.Errorf("original %s was modified", f)
		}
		if strings.HasSuffix(f, ".json") && !json.Valid(b) {
			t.Errorf("%s is not valid JSON", publicName(f))
		}
	}
	for _, s := range secrets {
		if strings.Contains(stderr.String(), s) {
			t.Errorf("stderr shows the original %q", s)
		}
	}
	if !strings.Contains(stderr.String(), "redact: replaced ") || !strings.Contains(stderr.String(), "do NOT publish") {
		t.Errorf("stderr:\n%s", stderr.String())
	}

	// Consistent across files: the worker's placeholder is the same in the
	// static and dynamic JSON and in the Markdown.
	var st, dyn struct {
		Hostname string `json:"hostname"`
	}
	json.Unmarshal([]byte(pub["static.json"]), &st)
	json.Unmarshal([]byte(pub["after.json"]), &dyn)
	if !regexp.MustCompile(`^host-\d+$`).MatchString(st.Hostname) || st.Hostname != dyn.Hostname || !strings.Contains(pub["out.md"], "## Server "+st.Hostname+" (worker)") {
		t.Fatalf("worker placeholder static %q dynamic %q", st.Hostname, dyn.Hostname)
	}
	var run struct {
		Run struct {
			ID     string            `json:"run_id"`
			Labels map[string]string `json:"labels"`
			Host   struct {
				Hostname string `json:"hostname"`
			} `json:"generator_host"`
		} `json:"run"`
		Target struct {
			ProxyHost string `json:"proxy_host"`
			FileURL   string `json:"file_url"`
		} `json:"target"`
		Preflight struct {
			Addrs []string `json:"proxy_resolved_addresses"`
		} `json:"preflight"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal([]byte(pub["run.json"]), &run); err != nil {
		t.Fatal(err)
	}
	if run.Run.ID != rep.Run.ID || run.Status != rep.Status {
		t.Errorf("run id or status changed: %+v", run)
	}
	if !regexp.MustCompile(`^proxy-\d+\.example$`).MatchString(run.Target.ProxyHost) ||
		!regexp.MustCompile(`^https://files-\d+\.example:8443/bench/test-100MiB\.bin$`).MatchString(run.Target.FileURL) {
		t.Errorf("target %+v", run.Target)
	}
	if len(run.Preflight.Addrs) != 2 || !strings.HasPrefix(run.Preflight.Addrs[0], "192.0.2.") || !strings.HasPrefix(run.Preflight.Addrs[1], "2001:db8::") {
		t.Errorf("addresses %v", run.Preflight.Addrs)
	}
	// The same IP inside free text maps to the same placeholder.
	if !strings.Contains(pub["run.json"], "dial tcp "+run.Preflight.Addrs[0]+":20000: connect: connection refused ("+run.Target.ProxyHost+")") {
		t.Errorf("error sample not mapped consistently")
	}
	// --keep-labels: note kept; others redacted; the digest is always redacted.
	if run.Run.Labels["note"] != "after-tcp-tuning" || run.Run.Labels["exit"] != labelRedacted || run.Run.Labels["worker"] != labelRedacted {
		t.Errorf("labels %v", run.Run.Labels)
	}
	if !strings.Contains(pub["out.md"], "exit=<redacted>") || !strings.Contains(pub["out.md"], "note=after-tcp-tuning") || !strings.Contains(pub["out.md"], "worker=<redacted>") {
		t.Errorf("Markdown labels")
	}
	// Kept: numbers, sysctl values, kernel, roles, run id.
	for _, keep := range []string{"93750\\t125000\\t375000", "6.8.0-48-generic", `"role": "worker"`, "AMD EPYC 7B13"} {
		if !strings.Contains(pub["static.json"], keep) {
			t.Errorf("static lost %q", keep)
		}
	}
	if !strings.Contains(pub["out.md"], "TCPRcvQDrop +88628") || !strings.Contains(pub["out.md"], rep.Run.ID) {
		t.Errorf("report lost numbers or run id")
	}
	if !strings.Contains(pub["static.json"], `"value": "/system.slice/docker-ctr-1.scope"`) {
		t.Errorf("container id not replaced:\n%s", pub["static.json"][strings.Index(pub["static.json"], `"cgroup"`):][:120])
	}
	if mp, err := os.ReadFile(filepath.Join(dir, "redact-map.json")); err != nil || !bytes.Contains(mp, []byte("gen-pl-prod-01")) {
		t.Errorf("map file %v", err)
	}

	// Safety check: a planted leak (an original glued into a longer token,
	// which token replacement leaves alone) is caught; the file is named,
	// the value is not, and the leaking copy is removed.
	planted := filepath.Join(dir, "notes.txt")
	os.WriteFile(planted, []byte("bench host was XXgen-pl-prod-01 today\n"), 0o644)
	stderr.Reset()
	code := runRedact([]string{files[0], planted}, &stdout, &stderr)
	if code != exitFail || !strings.Contains(stderr.String(), "LEAK: "+publicName(planted)) || strings.Contains(stderr.String(), "gen-pl-prod-01") {
		t.Fatalf("planted leak: exit %d %q", code, stderr.String())
	}
	if _, err := os.Stat(publicName(planted)); !os.IsNotExist(err) {
		t.Error("the leaking copy was not removed")
	}
	// checkLeaks directly: a value appended after writing is found.
	pubRun := publicName(runPath)
	f, _ := os.OpenFile(pubRun, os.O_APPEND|os.O_WRONLY, 0o644)
	f.WriteString("cdn.files-acme.com")
	f.Close()
	leaked, err := checkLeaks([]string{pubRun}, []*redactMapping{{Category: catURLHost, Original: "cdn.files-acme.com", Placeholder: "files-1.example"}})
	if err != nil || len(leaked) != 1 || strings.Contains(leaked[0], "cdn.files-acme.com") {
		t.Errorf("checkLeaks %v %v", leaked, err)
	}
	if code := runRedact([]string{pubRun}, &stdout, &stderr); code != exitUsage {
		t.Errorf("redacting a .public file: exit %d", code)
	}
}
