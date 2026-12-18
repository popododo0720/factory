package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/popododo0720/factory/internal/api"
	"github.com/popododo0720/factory/internal/compute"
	"github.com/popododo0720/factory/internal/domain"
	"github.com/popododo0720/factory/internal/gateway"
	"github.com/popododo0720/factory/internal/runnerwire"
	"github.com/popododo0720/factory/internal/store"
)

// TestMain runs main itself when a test starts this binary as factoryd.
func TestMain(m *testing.M) {
	if os.Getenv("FACTORYD_TEST_MAIN") == "1" {
		os.Args = append([]string{"factoryd"}, os.Args[1:]...)
		main()
		return
	}
	os.Exit(m.Run())
}

// `factoryd pair` prints a code that pairs the first device, once.
func TestPair(t *testing.T) {
	db := filepath.Join(t.TempDir(), "factory.db")
	var out, errb bytes.Buffer
	if code := run(context.Background(), []string{"pair", "--db", db, "--public-url", "https://f.example"}, &out, &errb); code != 0 {
		t.Fatalf("exit %d: %s", code, errb.String())
	}
	m := regexp.MustCompile(`(?m)^code:    (\S+)\nexpires: (\S+)\nlink:    https://f\.example/#pair=(\S+)\n$`).FindStringSubmatch(out.String())
	if m == nil || m[1] != m[3] {
		t.Fatalf("output %q", out.String())
	}
	if exp, err := time.Parse(time.RFC3339, m[2]); err != nil || time.Until(exp) < 9*time.Minute || time.Until(exp) > 10*time.Minute {
		t.Errorf("expires %s", m[2])
	}
	st, err := store.Open(context.Background(), db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := api.New(st, api.Rules{}, nil, nil)
	if _, _, err := svc.Pair(context.Background(), m[1], "laptop"); err != nil {
		t.Fatalf("pair with the printed code: %v", err)
	}
	if _, _, err := svc.Pair(context.Background(), m[1], "phone"); err == nil {
		t.Error("the code worked twice")
	}
	out.Reset()
	run(context.Background(), []string{"pair", "--db", db}, &out, &errb)
	if strings.Contains(out.String(), "link") {
		t.Errorf("link without a public URL: %q", out.String())
	}
}

func TestUsage(t *testing.T) {
	for _, args := range [][]string{nil, {"nope"}, {"pair"}, {"serve", "--db", "x"}, {"pair", "--db", "x", "extra"}, {"pair", "--bogus"},
		{"serve", "--db", "x", "--api-addr", ":0"}, {"serve", "--db", "x", "--api-addr", ":0", "--config", "c.json"},
		{"serve", "--db", "x", "--api-addr", ":0", "--runner-addr", ":0", "--config", "c.json"},
		{"pair", "--db", "x", "--config", "c.json"}, {"pod-run", "--db", "x"}, {"pod-run", "--db", "x", "--agent", ""},
		{"pair", "--db", "x", "--agent", "ag_1"}} {
		if code := run(context.Background(), args, io.Discard, io.Discard); code != 2 {
			t.Errorf("%q: exit %d, want 2", args, code)
		}
	}
	// A public URL outside the set stops the start before the database is
	// opened, and the message leaves the value out.
	db := filepath.Join(t.TempDir(), "factory.db")
	for _, cmd := range []string{"pair", "serve"} {
		var errb bytes.Buffer
		args := []string{cmd, "--db", db, "--public-url", "https://u:hunter2@f.example/"}
		if cmd == "serve" {
			args = append(args, "--api-addr", "127.0.0.1:0", "--runner-addr", "127.0.0.1:0", "--blob-dir", t.TempDir(), "--config", config(t, goodConfig))
		}
		if code := run(context.Background(), args, io.Discard, &errb); code != 2 || !strings.Contains(errb.String(), "--public-url") || strings.Contains(errb.String(), "hunter2") {
			t.Errorf("%s: exit %d, %q", cmd, code, errb.String())
		}
	}
	// So does a config that is not right; the message names what is wrong.
	// The context is done, so a serve that starts anyway returns at once.
	done, cancel := context.WithCancel(context.Background())
	cancel()
	for _, c := range []struct{ file, want string }{
		{"", "cannot read"},
		{`{"harnesses":{"pi":{}}}`, "limits"},
		{`{"harnesses":{},"limits":{}}`, "harnesses"},
		{`{"harnesses":{"":{}},"limits":` + goodLimits + `}`, "harnesses"},
		{`{"harnesses":{"pi":{}},"limits":{"maxRunningPods":6,"maxAlwaysOnPods":3,"maxDepth":3,"maxChildren":8}}`, "limits"},
		{`{"harnesses":{"pi":{}},"limits":{"maxRunningPods":6,"maxAlwaysOnPods":6,"maxDepth":3,"maxChildren":8,"sleepAfterIdle":"10m"}}`, "maxAlwaysOnPods"},
		{`{"harnesses":{"pi":{}},"limits":{"maxRunningPods":6,"maxAlwaysOnPods":3,"maxDepth":-1,"maxChildren":8,"sleepAfterIdle":"10m"}}`, "negative"},
		{`{"harnesses":{"pi":{}},"limits":{"maxRunningPods":6,"maxAlwaysOnPods":3,"maxDepth":3,"maxChildren":8,"sleepAfterIdle":"soon"}}`, "sleepAfterIdle"},
		{`{"harnesses":{"pi":{}},"limits":{"maxRunningPods":6,"maxAlwaysOnPods":3,"maxDepth":3,"maxChilds":8,"sleepAfterIdle":"10m"}}`, "limits.maxChildren: required"},
		{`{"harnesses":{"pi":{}},"limits":` + goodLimits + `,"limit":{}}`, "a key other than"},
		{goodConfig + `{}`, "after"},
		{`[]`, "JSON object"},
		// keys spelled exactly, each once, anywhere
		{`{"harnesses":{"pi":{}},"limits":{"maxRunningPods":6,"maxAlwaysOnPods":3,"maxDepth":3,"maxChildren":1,"MAXCHILDREN":2,"sleepAfterIdle":"10m"}}`, "limits.a key other than"},
		{`{"harnesses":{"pi":{}},"limits":{"maxRunningPods":6,"maxAlwaysOnPods":3,"maxDepth":3,"maxChildren":1,"maxChildren":2,"sleepAfterIdle":"10m"}}`, "twice"},
		{`{"harnesses":{"pi":{},"pi":{}},"limits":` + goodLimits + `}`, "twice"},
		{`{"Harnesses":{"pi":{}},"harnesses":{"pi":{}},"limits":` + goodLimits + `}`, "a key other than"},
		{"{\"harnesses\":{\"p\xffi\":{}},\"limits\":" + goodLimits + "}", "UTF-8"},
		// a value from the file is never printed
		{`{"harnesses":{"pi":{}},"limits":{"maxRunningPods":6,"maxAlwaysOnPods":3,"maxDepth":3,"maxChildren":31415.9265e1,"sleepAfterIdle":"10m"}}`, "limits.maxChildren: want a whole number"},
		{`{"harnesses":{"pi":{}},"limits":{"maxRunningPods":6,"maxAlwaysOnPods":3,"maxDepth":3,"maxChildren":"8","sleepAfterIdle":"10m"}}`, "limits.maxChildren: want a whole number"},
		{`{"harnesses":{"pi":{}},"limits":{"maxRunningPods":6,"maxAlwaysOnPods":3,"maxDepth":3,"maxChildren":8,"sleepAfterIdle":"31415s9265"}}`, "sleepAfterIdle"},
		// cluster: read as strictly, then checked by compute.Config.Validate
		{withCluster(goodHarnesses, `[]`), "cluster: want an object"},
		{withCluster(goodHarnesses, `{"namespace":"a","runtimeClass":"r","runnerImage":"i","workspace":`+goodWorkspace+`}`), "cluster.runnerURL: required"},
		{withCluster(goodHarnesses, `{"namespace":"a","runtimeClass":"r","runnerImage":"i","runnerURL":"ws://h:1","workspace":`+goodWorkspace+`,"MAXCHILDREN":1}`), "cluster.a key other than"},
		{withCluster(goodHarnesses, `{"namespace":"a","runtimeClass":"r","runnerImage":"i","runnerURL":"ws://h:1","workspace":{"size":"20Gi"}}`), "cluster.workspace.storageClass: required"},
		{withCluster(goodHarnesses, `{"namespace":31415,"runtimeClass":"r","runnerImage":"i","runnerURL":"ws://h:1","workspace":`+goodWorkspace+`}`), "cluster.namespace: want a string"},
		{withCluster(goodHarnesses, `{"namespace":null,"runtimeClass":"r","runnerImage":"i","runnerURL":"ws://h:1","workspace":`+goodWorkspace+`}`), "cluster.namespace: want a string"},
		{withCluster(goodHarnesses, `{"namespace":"a","runtimeClass":"r","runnerImage":"i","runnerURL":"http://31415:1","workspace":`+goodWorkspace+`}`), "cluster.runnerURL: want ws://"},
		{withCluster(goodHarnesses, `{"namespace":"a","runtimeClass":"r","runnerImage":"i","runnerURL":"ws://h:1","workspace":{"size":"31415X","storageClass":""}}`), "cluster.workspace.size"},
		{withCluster(`{"pi":{}}`, goodCluster), "harnesses.<a harness>.image: required"},
		{withCluster(`{"pi":[]}`, goodCluster), "harnesses: a harness: want an object"},
		{withCluster(`{"pi":{"image":"i","adapter":"node main.js"}}`, goodCluster), "harnesses.<a harness>.adapter: want a list of strings"},
		{withCluster(`{"pi":{"image":"i","adapter":["node",null]}}`, goodCluster), "harnesses.<a harness>.adapter: want a list of strings"},
		{withCluster(`{"pi":{"image":"i","adapter":[]}}`, goodCluster), "adapter: want a command"},
		{withCluster(`{"pi":{"image":"","adapter":["a"]}}`, goodCluster), "image: want an image"},
		{withCluster(`{"pi":{"image":"i","adapter":["a"],"MAXCHILDREN":1}}`, goodCluster), "harnesses.<a harness>.a key other than"},
		{withCluster(`{"pi":{"image":"i","adapter":["a"]},"pi31415":{"adapter":["a"]}}`, goodCluster), "harnesses.<a harness>.image: required"},
		{withCluster(goodHarnesses, `{"namespace":"a","runtimeClass":"r","runnerImage":"i","runnerURL":"ws://h:1","workspace":`+goodWorkspace+`,"resources":[]}`), "cluster.resources: want an object"},
		{withCluster(goodHarnesses, `{"namespace":"a","runtimeClass":"r","runnerImage":"i","runnerURL":"ws://h:1","workspace":`+goodWorkspace+`,"resources":{"requests":{"cpu":"250m","memory":"256Mi"},"limits":{"cpu":"500m","memory":"512Mi"},"runtimeOverhead":{"cpu":"0","memory":"0"},"nodeReserve":{"cpu":"0","memory":"0"}}}`), "cluster.resources.alwaysOnHeadroom: required"},
		{withCluster(goodHarnesses, `{"namespace":"a","runtimeClass":"r","runnerImage":"i","runnerURL":"ws://h:1","workspace":`+goodWorkspace+`,"resources":{"requests":{"cpu":"250m","memory":"256Mi"},"limits":{"cpu":"500m","memory":"512Mi"},"runtimeOverhead":{"cpu":"0","memory":"0"},"nodeReserve":{"cpu":"0","memory":"0"},"alwaysOnHeadroom":{"cpu":"0","memory":"0"},"MAXCHILDREN":{"cpu":"0","memory":"0"}}}`), "cluster.resources.a key other than"},
		{withCluster(goodHarnesses, `{"namespace":"a","runtimeClass":"r","runnerImage":"i","runnerURL":"ws://h:1","workspace":`+goodWorkspace+`,"resources":{"requests":{"cpu":31415,"memory":"256Mi"},"limits":{"cpu":"500m","memory":"512Mi"},"runtimeOverhead":{"cpu":"0","memory":"0"},"nodeReserve":{"cpu":"0","memory":"0"},"alwaysOnHeadroom":{"cpu":"0","memory":"0"}}}`), "cluster.resources.requests.cpu: want a string"},
		{withCluster(goodHarnesses, `{"namespace":"a","runtimeClass":"r","runnerImage":"i","runnerURL":"ws://h:1","workspace":`+goodWorkspace+`,"resources":{"requests":{"cpu":"31415bad","memory":"256Mi"},"limits":{"cpu":"500m","memory":"512Mi"},"runtimeOverhead":{"cpu":"0","memory":"0"},"nodeReserve":{"cpu":"0","memory":"0"},"alwaysOnHeadroom":{"cpu":"0","memory":"0"}}}`), "cluster.resources.requests.cpu"},
		{withCluster(goodHarnesses, `{"namespace":"a","runtimeClass":"r","runnerImage":"i","runnerURL":"ws://h:1","workspace":`+goodWorkspace+`,"priorityClasses":[]}`), "cluster.priorityClasses: want an object"},
		{withCluster(goodHarnesses, `{"namespace":"a","runtimeClass":"r","runnerImage":"i","runnerURL":"ws://h:1","workspace":`+goodWorkspace+`,"priorityClasses":{"alwaysOn":"a"}}`), "cluster.priorityClasses.onDemand: required"},
		{withCluster(goodHarnesses, `{"namespace":"a","runtimeClass":"r","runnerImage":"i","runnerURL":"ws://h:1","workspace":`+goodWorkspace+`,"priorityClasses":{"alwaysOn":"Bad 31415","onDemand":"d"}}`), "cluster.priorityClasses.alwaysOn"},
	} {
		path := filepath.Join(t.TempDir(), "c.json")
		if c.file != "" {
			path = config(t, c.file)
		}
		var errb bytes.Buffer
		code := run(done, []string{"serve", "--db", db, "--api-addr", "127.0.0.1:0", "--runner-addr", "127.0.0.1:0", "--blob-dir", t.TempDir(), "--config", path}, io.Discard, &errb)
		if code != 2 || !strings.Contains(errb.String(), "--config: ") || !strings.Contains(errb.String(), c.want) ||
			strings.Contains(errb.String(), "31415") || strings.Contains(errb.String(), "MAXCHILDREN") {
			t.Errorf("%s: exit %d, %q", c.file, code, errb.String())
		}
	}
	if _, err := os.Stat(db); !os.IsNotExist(err) {
		t.Errorf("the database was opened: %v", err)
	}
	if code := run(context.Background(), []string{"help"}, io.Discard, io.Discard); code != 0 {
		t.Errorf("help: exit %d", code)
	}
}

const (
	goodLimits = `{"maxRunningPods":6,"maxAlwaysOnPods":3,"maxDepth":3,"maxChildren":8,"sleepAfterIdle":"10m"}`
	// The shape the chart renders: harness entries keep their own fields.
	goodConfig = `{"harnesses":{"pi":{"image":"ghcr.io/x/pi:1","adapter":["node","main.js"]}},"limits":` + goodLimits + `}`
	// Example data, no environment's values.
	goodHarnesses = `{"pi":{"image":"registry.example/pi:1","adapter":["node","main.js"]}}`
	goodWorkspace = `{"size":"20Gi","storageClass":""}`
	goodCluster   = `{"namespace":"agents-x","runtimeClass":"rc-x","runnerImage":"registry.example/runner:1","runnerURL":"ws://factory-runner.factory.svc:8081","workspace":` + goodWorkspace + `}`
	goodResources = `{"requests":{"cpu":"250m","memory":"256Mi"},"limits":{"cpu":"1000m","memory":"1Gi"},"runtimeOverhead":{"cpu":"100m","memory":"128Mi"},"nodeReserve":{"cpu":"250m","memory":"512Mi"},"alwaysOnHeadroom":{"cpu":"350m","memory":"384Mi"}}`
	goodPriority  = `{"alwaysOn":"factory-always-on","onDemand":"factory-on-demand"}`
	fullCluster   = `{"namespace":"agents-x","runtimeClass":"rc-x","runnerImage":"registry.example/runner:1","runnerURL":"ws://factory-runner.factory.svc:8081","workspace":` + goodWorkspace + `,"resources":` + goodResources + `,"priorityClasses":` + goodPriority + `}`
)

func withCluster(harnesses, cluster string) string {
	return `{"harnesses":` + harnesses + `,"limits":` + goodLimits + `,"cluster":` + cluster + `}`
}

func config(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadConfig(t *testing.T) {
	limits := domain.Limits{MaxDepth: 3, MaxChildren: 8, MaxRunningPods: 6, MaxAlwaysOnPods: 3, SleepAfterIdle: 10 * time.Minute}
	// Without cluster: the names count, what a harness holds is not read (fv
	// and the chart's pi: {}), and there is no compute config.
	for _, f := range []string{goodConfig, `{"harnesses":{"pi":{}},"limits":` + goodLimits + `}`} {
		r, c, err := loadConfig(config(t, f))
		if err != nil || len(r.Harnesses) != 1 || !r.Harnesses["pi"] || r.Limits != limits || c != nil {
			t.Errorf("%s: %+v, %+v, %v", f, r, c, err)
		}
	}
	// With it: the same rules, and the cluster part read whole.
	r, c, err := loadConfig(config(t, withCluster(goodHarnesses, goodCluster)))
	want := compute.Config{
		Namespace: "agents-x", RuntimeClass: "rc-x", RunnerImage: "registry.example/runner:1",
		RunnerURL: "ws://factory-runner.factory.svc:8081", Workspace: compute.Workspace{Size: "20Gi"},
		Harnesses: map[domain.HarnessName]compute.Harness{"pi": {Image: "registry.example/pi:1", Adapter: []string{"node", "main.js"}}},
	}
	if err != nil || !r.Harnesses["pi"] || r.Limits != limits || c == nil || !reflect.DeepEqual(*c, want) {
		t.Errorf("%+v, %+v, %v", r, c, err)
	}
	r2, c2, err := loadConfig(config(t, withCluster(goodHarnesses, fullCluster)))
	want.Resources = compute.PodResources{
		Requests:         compute.ResourcePair{CPU: "250m", Memory: "256Mi"},
		Limits:           compute.ResourcePair{CPU: "1000m", Memory: "1Gi"},
		RuntimeOverhead:  compute.ResourcePair{CPU: "100m", Memory: "128Mi"},
		NodeReserve:      compute.ResourcePair{CPU: "250m", Memory: "512Mi"},
		AlwaysOnHeadroom: compute.ResourcePair{CPU: "350m", Memory: "384Mi"},
	}
	want.PriorityClasses = compute.PriorityClasses{AlwaysOn: "factory-always-on", OnDemand: "factory-on-demand"}
	if err != nil || !r2.Harnesses["pi"] || r2.Limits != limits || c2 == nil || !reflect.DeepEqual(*c2, want) {
		t.Errorf("fullCluster: %+v, %+v, %v", r2, c2, err)
	}
}

// serve answers the API on its address and stops cleanly when told to. A
// device paired with a `factoryd pair` code creates a root agent with the
// harness of the config and reads it back; one the config lacks is refused.
func TestServe(t *testing.T) {
	db := filepath.Join(t.TempDir(), "factory.db")
	var out bytes.Buffer
	if code := run(context.Background(), []string{"pair", "--db", db}, &out, io.Discard); code != 0 {
		t.Fatal("pair")
	}
	pairCode := strings.Fields(out.String())[1]
	cfg := config(t, goodConfig)
	ctx, cancel := context.WithCancel(context.Background())
	pr, pw := io.Pipe()
	done := make(chan int)
	blobDir := filepath.Join(t.TempDir(), "blobs") // missing: serve makes it
	go func() {
		done <- run(ctx, []string{"serve", "--db", db, "--api-addr", "127.0.0.1:0", "--runner-addr", "127.0.0.1:0", "--blob-dir", blobDir, "--config", cfg}, io.Discard, pw)
		pw.Close()
	}()
	lines := bufio.NewReader(pr)
	line, err := lines.ReadString('\n')
	addr, ok := strings.CutPrefix(strings.TrimSpace(line), "factoryd: api on ")
	if err != nil || !ok {
		t.Fatalf("first line %q, %v", line, err)
	}
	line, err = lines.ReadString('\n')
	runnerAddr, ok := strings.CutPrefix(strings.TrimSpace(line), "factoryd: runner port on ")
	if err != nil || !ok {
		t.Fatalf("second line %q, %v", line, err)
	}
	go io.Copy(io.Discard, lines)
	resp, err := http.Post("http://"+addr+"/api/v1/pair", "application/json", strings.NewReader(`{"code":"ZZZZ-ZZZZ","name":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(b), `"pairing_code_invalid"`) {
		t.Errorf("%d %s", resp.StatusCode, b)
	}
	call := func(method, path, token, body string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, "http://"+addr+path, strings.NewReader(body))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	_, paired := call("POST", "/api/v1/pair", "", `{"code":"`+pairCode+`","name":"laptop"}`)
	var p struct{ Token string }
	json.Unmarshal([]byte(paired), &p)
	st, body := call("POST", "/api/v1/agents", p.Token, `{"name":"lead","harness":"pi","model":"m1","lifetime":{"type":"standing","pod":"always"}}`)
	if st != http.StatusCreated || !strings.Contains(body, `"name":"lead"`) {
		t.Errorf("spawn: %d %s", st, body)
	}
	st, body = call("POST", "/api/v1/agents", p.Token, `{"name":"cc","harness":"claude-code","model":"m1","lifetime":{"type":"standing","pod":"on_demand"}}`)
	if st != http.StatusConflict || !strings.Contains(body, `"reason":"unknown_harness"`) {
		t.Errorf("unknown harness: %d %s", st, body)
	}
	if st, body := call("GET", "/api/v1/agents", p.Token, ""); st != http.StatusOK || strings.Count(body, `"id":"ag_`) != 1 {
		t.Errorf("list: %d %s", st, body)
	}
	_, body = call("GET", "/api/v1/agents", p.Token, "")
	var list struct{ Agents []struct{ ID string } }
	json.Unmarshal([]byte(body), &list)
	if len(list.Agents) != 1 {
		t.Fatalf("agents %s", body)
	}
	lead := list.Agents[0]
	st, body = call("POST", "/api/v1/agents/"+lead.ID+"/turns", p.Token, `{"input":"hi","key":"m1"}`)
	var tu struct{ ID string }
	json.Unmarshal([]byte(body), &tu)
	if st != http.StatusCreated || !strings.Contains(body, `"state":{"type":"queued","reason":""}`) {
		t.Errorf("send: %d %s", st, body)
	}
	// The loop may have moved the turn on (it waits for a pod) in between.
	if st, again := call("POST", "/api/v1/agents/"+lead.ID+"/turns", p.Token, `{"input":"hi","key":"m1"}`); st != http.StatusOK || !strings.Contains(again, `"id":"`+tu.ID+`"`) {
		t.Errorf("resend: %d %s", st, again)
	}
	if st, got := call("GET", "/api/v1/turns/"+tu.ID, p.Token, ""); st != http.StatusOK || !strings.Contains(got, `"id":"`+tu.ID+`"`) {
		t.Errorf("get turn: %d %s", st, got)
	}
	// Streams: the turn's records from the first, and Follow woken by the
	// next commit of this process (AfterCommit is wired).
	open := func(path string) *bufio.Reader {
		req, _ := http.NewRequest("GET", "http://"+addr+path, nil)
		req.Header.Set("Authorization", "Bearer "+p.Token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: %v %v", path, resp, err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return bufio.NewReader(resp.Body)
	}
	readUntil := func(r *bufio.Reader, want string) {
		t.Helper()
		got := make(chan bool, 1)
		go func() {
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					got <- false
					return
				}
				if strings.Contains(l, want) {
					got <- true
					return
				}
			}
		}()
		select {
		case ok := <-got:
			if !ok {
				t.Fatalf("stream ended before %s", want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("no %s", want)
		}
	}
	turnStream := open("/api/v1/turns/" + tu.ID + "/stream")
	readUntil(turnStream, `"type":"turn_input"`)
	follow := open("/api/v1/follow")
	if st, _ := call("POST", "/api/v1/agents/"+lead.ID+"/turns", p.Token, `{"input":"again"}`); st != http.StatusCreated {
		t.Errorf("send again: %d", st)
	}
	readUntil(follow, `"input":"again"`)
	// A runner connected on the runner port.
	out.Reset()
	if code := run(context.Background(), []string{"pod-run", "--db", db, "--agent", lead.ID}, &out, io.Discard); code != 0 {
		t.Fatal("pod-run")
	}
	var token string
	for _, l := range strings.Fields(out.String()) {
		if v, ok := strings.CutPrefix(l, "FACTORY_TOKEN="); ok {
			token = v
		}
	}
	dctx, dcancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer dcancel()
	rc, _, err := websocket.Dial(dctx, "ws://"+runnerAddr, &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.CloseNow()
	if _, m, err := rc.Read(dctx); err != nil || !strings.Contains(string(m), `"type":"ack"`) {
		t.Fatalf("hello %s, %v", m, err)
	}
	// The same port takes the run's blob uploads, with the same token, and
	// keeps them in --blob-dir.
	shot := []byte("a screenshot")
	h := sha256.Sum256(shot)
	name := hex.EncodeToString(h[:])
	put := func(token string) int {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPut, "http://"+runnerAddr+"/blobs/"+name, bytes.NewReader(shot))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if code := put(token); code != http.StatusCreated {
		t.Errorf("upload: %d", code)
	}
	if b, err := os.ReadFile(filepath.Join(blobDir, name[:2], name)); err != nil || !bytes.Equal(b, shot) {
		t.Errorf("kept %q, %v", b, err)
	}
	if code := put(p.Token); code != http.StatusUnauthorized {
		t.Errorf("upload with a device token: %d", code)
	}
	// A refusal on this port does not wait for a body that is not coming
	// (Blobs' read deadline reaches the connection through the mux).
	raw, err := net.Dial("tcp", runnerAddr)
	if err != nil {
		t.Fatal(err)
	}
	raw.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(raw, "PUT /blobs/%s HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n\r\nthe first bytes.", name)
	if res, err := http.ReadResponse(bufio.NewReader(raw), nil); err != nil || res.StatusCode != http.StatusUnauthorized || !res.Close {
		t.Errorf("stalled refusal: %v, %v", res, err)
	}
	raw.Close()
	// An upload in flight, its body stalled, does not hold serve up.
	// (That serve waits for the handlers is TestGate.)
	stalled, err := net.Dial("tcp", runnerAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer stalled.Close()
	fmt.Fprintf(stalled, "PUT /blobs/%s HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer %s\r\nContent-Length: 1000\r\n\r\nthe first", name, token)
	// Its handler is in blobfile.Put once the temporary file is there; it
	// removes the file when it returns.
	putting := func() bool { m, _ := filepath.Glob(filepath.Join(blobDir, name[:2], ".put-*")); return len(m) > 0 }
	for start := time.Now(); !putting(); time.Sleep(5 * time.Millisecond) {
		if time.Since(start) > 5*time.Second {
			t.Fatal("the stalled upload did not start")
		}
	}
	// Open streams and runner connections do not hold shutdown up (it would
	// wait 10 s and fail), and serve returns only after the runner
	// connection's handler has.
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("exit %d", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not stop")
	}
	if putting() {
		t.Error("the stalled upload's temporary file is still there")
	}
	// What the loop told the runner before the end may still be buffered.
	for {
		if _, _, err := rc.Read(dctx); err != nil {
			if dctx.Err() != nil {
				t.Error("the runner connection is still open")
			}
			break
		}
	}
}

// The runner port, with the real pod-token check: a runner with the token of
// a live pod run gets its records stored as that (agent, run); a device
// token, and the same pod token after its run ended, get no connection.
func TestRunnerPortReadsPodTokens(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "factory.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := api.New(st, api.Rules{Harnesses: map[domain.HarnessName]bool{"pi": true}, Limits: domain.Limits{MaxRunningPods: 2, MaxAlwaysOnPods: 1}}, nil, nil)
	lead, err := svc.Spawn(ctx, domain.UserPrincipal("dv_1"), domain.SpawnRequest{Name: "lead", Harness: "pi", Model: "m",
		Lifetime: domain.Standing{Pod: domain.AlwaysOn}})
	if err != nil {
		t.Fatal(err)
	}
	run, token, err := svc.NewPodRun(ctx, lead.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	// The store takes records of the agent's Running turn only.
	if _, _, err := st.CreateTurn(ctx, time.Now(), store.NewTurn{ID: "tu_1", NewSession: "se_1", Agent: lead.ID, From: domain.UserPrincipal("dv_1"),
		Session: domain.NewSession{}, Input: "x"}, func(domain.Agent, domain.Turn, domain.Tree) (json.RawMessage, error) {
		return json.RawMessage(`{}`), nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Schedule(ctx, time.Now(), func(domain.Snapshot) domain.Plan { return domain.Plan{Dispatch: []domain.TurnID{"tu_1"}} }); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(gateway.New(st, podAuth(svc), func() {}))
	defer srv.Close()
	dial := func(token string) (*websocket.Conn, error) {
		dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		c, _, err := websocket.Dial(dctx, "ws"+strings.TrimPrefix(srv.URL, "http"),
			&websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + token}}})
		return c, err
	}

	c, err := dial(token)
	if err != nil {
		t.Fatal(err)
	}
	defer c.CloseNow()
	b, _ := json.Marshal(runnerwire.FromRunner{PodRun: string(run), Seq: 1, At: time.Now(),
		Event: json.RawMessage(`{"type":"step_start","turn_id":"tu_1","step":1}`)})
	rctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var hello runnerwire.ToRunner
	if _, m, err := c.Read(rctx); err != nil || json.Unmarshal(m, &hello) != nil || hello.Type != runnerwire.TypeAck || hello.AckSeq != 0 {
		t.Fatalf("hello %s, %v", m, err)
	}
	if err := c.Write(rctx, websocket.MessageText, b); err != nil {
		t.Fatal(err)
	}
	var ack runnerwire.ToRunner
	if _, m, err := c.Read(rctx); err != nil || json.Unmarshal(m, &ack) != nil || ack.AckSeq != 1 {
		t.Fatalf("ack %s, %v", m, err)
	}
	evs, _, _ := st.EventsAfter(ctx, 0, store.EventFilter{}, 100)
	if last := evs[len(evs)-1]; last.Source != domain.SourceAdapter || last.Agent != lead.ID || last.PodRun != run || last.Turn != "tu_1" {
		t.Errorf("stored %+v", last)
	}

	p, _ := svc.NewLocalPairing(ctx)
	_, devToken, err := svc.Pair(ctx, p.Code, "laptop")
	if err != nil {
		t.Fatal(err)
	}
	if c, err := dial(devToken); err == nil {
		c.CloseNow()
		t.Error("a device token opened the runner port")
	}
	if err := st.EndPodRun(ctx, run, time.Now(), json.RawMessage(`{}`)); err != nil {
		t.Fatal(err)
	}
	if c, err := dial(token); err == nil {
		c.CloseNow()
		t.Error("the token of an ended run opened the runner port")
	}
}

// pod-run starts a run and prints the runner's settings; again, it ends the
// live run first ("replaced"), whose token then stops working.
func TestPodRun(t *testing.T) {
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "factory.db")
	st, err := store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := api.New(st, api.Rules{Harnesses: map[domain.HarnessName]bool{"pi": true}, Limits: domain.Limits{MaxRunningPods: 2, MaxAlwaysOnPods: 1}}, nil, nil)
	lead, err := svc.Spawn(ctx, domain.UserPrincipal("dv_1"), domain.SpawnRequest{Name: "lead", Harness: "pi", Model: "m",
		Lifetime: domain.Standing{Pod: domain.AlwaysOn}})
	if err != nil {
		t.Fatal(err)
	}
	start := func() (pr, token string) {
		t.Helper()
		var out, errb bytes.Buffer
		if code := run(ctx, []string{"pod-run", "--db", db, "--agent", string(lead.ID)}, &out, &errb); code != 0 {
			t.Fatalf("exit %d %s", code, errb.String())
		}
		for _, l := range strings.Split(strings.TrimSpace(out.String()), "\n") {
			if v, ok := strings.CutPrefix(l, "FACTORY_POD_RUN="); ok {
				pr = v
			} else if v, ok := strings.CutPrefix(l, "FACTORY_TOKEN="); ok {
				token = v
			} else {
				t.Errorf("line %q", l)
			}
		}
		if a, r, err := svc.PodOf(ctx, token); err != nil || a != lead.ID || string(r) != pr {
			t.Fatalf("token: %q %q %v", a, r, err)
		}
		return pr, token
	}
	run1, token1 := start()
	run2, _ := start()
	if run1 == run2 {
		t.Error("same run")
	}
	if _, _, err := svc.PodOf(ctx, token1); err == nil {
		t.Error("the replaced run's token still works")
	}
	evs, _, _ := st.EventsAfter(ctx, 0, store.EventFilter{Types: []string{"pod_stopped"}}, 10)
	if len(evs) != 1 || string(evs[0].Payload) != `{"pod_run":"`+run1+`","reason":"replaced"}` {
		t.Errorf("pod_stopped %+v", evs)
	}
	var errb bytes.Buffer
	if code := run(ctx, []string{"pod-run", "--db", db, "--agent", "ag_nope"}, io.Discard, &errb); code != 1 {
		t.Errorf("unknown agent: exit %d %s", code, errb.String())
	}

	// Settings that cannot be written: the new run is ended again, and the
	// command fails.
	errb.Reset()
	if code := run(ctx, []string{"pod-run", "--db", db, "--agent", string(lead.ID)}, brokenWriter{}, &errb); code != 1 {
		t.Errorf("broken stdout: exit %d %s", code, errb.String())
	}
	evs, _, _ = st.EventsAfter(ctx, 0, store.EventFilter{Types: []string{"pod_stopped"}}, 10)
	if len(evs) != 3 || !strings.Contains(string(evs[2].Payload), `"reason":"not_delivered"`) {
		t.Errorf("pod_stopped %+v", evs)
	}
	if _, err := st.ReplacePodRun(ctx, lead.ID, "pr_check", make([]byte, store.HashLen), time.Now(), json.RawMessage(`{}`), "replaced"); err != nil {
		t.Fatal(err)
	}
	if evs, _, _ := st.EventsAfter(ctx, 0, store.EventFilter{Types: []string{"pod_stopped"}}, 10); len(evs) != 3 {
		t.Errorf("a live run was left behind: %+v", evs)
	}
}

type brokenWriter struct{}

func (brokenWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

// Review #35 r2: a real stdout whose reader is gone. Without SIGPIPE
// ignored, the process dies on the write and leaves a live run nobody has
// the token of; with it, the write fails, the run is ended (not_delivered),
// and the exit is 1.
func TestPodRunClosedStdout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no SIGPIPE")
	}
	ctx := context.Background()
	db := filepath.Join(t.TempDir(), "factory.db")
	st, err := store.Open(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := api.New(st, api.Rules{Harnesses: map[domain.HarnessName]bool{"pi": true}, Limits: domain.Limits{MaxRunningPods: 2, MaxAlwaysOnPods: 1}}, nil, nil)
	lead, err := svc.Spawn(ctx, domain.UserPrincipal("dv_1"), domain.SpawnRequest{Name: "lead", Harness: "pi", Model: "m",
		Lifetime: domain.Standing{Pod: domain.AlwaysOn}})
	if err != nil {
		t.Fatal(err)
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	pr.Close() // nobody reads
	cmd := exec.Command(os.Args[0], "pod-run", "--db", db, "--agent", string(lead.ID))
	cmd.Env = append(os.Environ(), "FACTORYD_TEST_MAIN=1")
	cmd.Stdout = pw
	var errb bytes.Buffer
	cmd.Stderr = &errb
	err = cmd.Run()
	pw.Close()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 {
		t.Fatalf("want exit 1, got %v (%s)", err, errb.String())
	}
	evs, _, err := st.EventsAfter(ctx, 0, store.EventFilter{Types: []string{"pod_started", "pod_stopped"}}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) != 2 || evs[1].Type != "pod_stopped" || !strings.Contains(string(evs[1].Payload), `"reason":"not_delivered"`) {
		t.Fatalf("records %+v (%s)", evs, errb.String())
	}
}

// Review #35 r3: with SIGPIPE ignored, pair to a stdout nobody reads must
// fail, not report a code it could not hand over.
func TestPairClosedStdout(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no SIGPIPE")
	}
	db := filepath.Join(t.TempDir(), "factory.db")
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	pr.Close() // nobody reads
	cmd := exec.Command(os.Args[0], "pair", "--db", db)
	cmd.Env = append(os.Environ(), "FACTORYD_TEST_MAIN=1")
	cmd.Stdout = pw
	var errb bytes.Buffer
	cmd.Stderr = &errb
	err = cmd.Run()
	pw.Close()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || !strings.Contains(errb.String(), "could not be written") {
		t.Fatalf("want exit 1 with the reason, got %v (%s)", err, errb.String())
	}
}
