package main

import (
	"bytes"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/anton7r/asynk/config"
	"github.com/anton7r/asynk/util"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// startAsynk runs asynk in a new folder with a task that builds src.txt into
// out/app.txt, and an app that runs it. The test binary is both programs.
func startAsynk(t *testing.T, manual bool) *Runner {
	t.Helper()
	t.Chdir(t.TempDir())
	t.Setenv("ASYNK_TEST_PROGRAM", "1")
	require.NoError(t, os.Mkdir("out", 0o755))
	writeFile(t, "src.txt", "one")
	yml := fmt.Sprintf(`
tasks:
  compile:
    type: build
    run: {command: %[1]q, args: [-test.run=^TestProgram$, compile]}
    include: 'src.txt'
  app:
    type: continuous
    run: {command: %[1]q, args: [-test.run=^TestProgram$, app]}
    include: 'out/*'
    dependencies: [compile]
`, filepath.ToSlash(os.Args[0]))
	cfg, err := config.LoadFromBytes([]byte(yml))
	require.NoError(t, err)

	commands, err := openControl(".")
	require.NoError(t, err)
	runner := NewRunner(cfg, zap.NewNop(), false, util.NewPlatform())
	runner.build.manual, runner.build.open = manual, true
	runner.Start()
	go commands.serve(runner)
	t.Cleanup(func() {
		commands.close()
		runner.Stop()
		assert.NoFileExists(t, controlPath("."))
	})
	return runner
}

func TestProgram(t *testing.T) {
	if os.Getenv("ASYNK_TEST_PROGRAM") == "" {
		t.Skip("runs in the tests of asynk build")
	}
	switch os.Args[len(os.Args)-1] {
	case "compile":
		source, _ := os.ReadFile("src.txt")
		if string(source) == "bad" {
			fmt.Println("src.txt is bad")
			os.Exit(1)
		}
		_ = os.WriteFile("out/app.txt", source, 0o600)
		os.Exit(0)
	case "app":
		version, _ := os.ReadFile("out/app.txt")
		fmt.Printf("app version %s\n", version)
		if string(version) == "crash" {
			os.Exit(1)
		}
		time.Sleep(time.Minute)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
}

func asynk(args ...string) (string, int) {
	var out bytes.Buffer
	code := runCommand(".", args, &out, &out)
	return out.String(), code
}

func TestManualBuild(t *testing.T) {
	runner := startAsynk(t, true)
	out, code := asynk("build")
	assert.Zero(t, code, out)
	assert.Contains(t, out, "app is running")

	writeFile(t, "src.txt", "two")
	assert.Eventually(t, func() bool { return strings.Contains(runner.Status(), "Not up to date: 1 changed files") }, 5*time.Second, 20*time.Millisecond)
	writeFile(t, "src.txt", "three")
	out, code = asynk("build")
	assert.Zero(t, code, out)
	assert.Regexp(t, `^Built: compile .*app is running`, out)
	out, _ = asynk("logs", "--task", "app", "--since-build")
	assert.Equal(t, "app version three\n", out)
	assert.Equal(t, 2, runner.build.tasks["compile"].runs, "both changes in one build")

	writeFile(t, "src.txt", "bad")
	for range 2 { // the second time without a change
		out, code = asynk("build")
		assert.Equal(t, 1, code)
		assert.Equal(t, "compile failed:\nsrc.txt is bad\nStill running from before this build: app.\n", out)
	}
	writeFile(t, "src.txt", "crash")
	out, code = asynk("build")
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "app stopped:\napp version crash")
	out, _ = asynk("status")
	assert.Contains(t, out, "Not up to date: the last build failed")
}

func TestBuildWaitsForAutomaticBuild(t *testing.T) {
	startAsynk(t, false)
	_, code := asynk("build")
	assert.Zero(t, code)
	writeFile(t, "src.txt", "two")
	out, code := asynk("build")
	assert.Zero(t, code, out)
	out, _ = asynk("logs", "--grep", "VERSION two")
	assert.Equal(t, "app | app version two\n", out)
}

func TestControlNeedsItsToken(t *testing.T) {
	commands, err := openControl(t.TempDir())
	require.NoError(t, err)
	defer commands.close()
	go commands.serve(&Runner{})
	response, err := http.Get(commands.address.URL + "/status")
	require.NoError(t, err)
	_ = response.Body.Close()
	assert.Equal(t, http.StatusUnauthorized, response.StatusCode)
}

func TestCommandWithoutAsynk(t *testing.T) {
	t.Chdir(t.TempDir())
	out, code := asynk("status")
	assert.Equal(t, 1, code)
	assert.Contains(t, out, "asynk is not running")
	_, code = asynk("build", "app")
	assert.Equal(t, 2, code)
}

func TestLogEntries(t *testing.T) {
	logs := &logBuffer{runs: map[string]int{}}
	logs.startRun("app")
	logs.add("app", "\x1b[31mWRN\x1b[0m > 4XX")
	logs.add("go", "main.go:9:13: cannot use")
	logs.add("app", "  error=Not Found") // belongs to the line of app
	logs.startRun("app")
	logs.add("app", "INF > ok")

	all, omitted := logs.entries(logFilter{limit: 2})
	assert.Equal(t, []string{"go | main.go:9:13: cannot use", "app | INF > ok"}, all)
	assert.Equal(t, 1, omitted)
	failures, _ := logs.entries(logFilter{errors: true})
	assert.Equal(t, []string{"app | WRN > 4XX\n  error=Not Found", "go | main.go:9:13: cannot use"}, failures)
	current, _ := logs.entries(logFilter{task: "app", currentRun: true})
	assert.Equal(t, []string{"INF > ok"}, current)
	found, _ := logs.entries(logFilter{grep: regexp.MustCompile("Not Found|cannot")})
	assert.Len(t, found, 2)

	for range 3 * keptLogLines {
		logs.add("app", "x")
	}
	assert.LessOrEqual(t, len(logs.lines), 2*keptLogLines)
}
