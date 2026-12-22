package main

import (
	"bufio"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// control lets asynk build, status and logs reach the asynk that runs in a
// folder: it listens on localhost and leaves its address there.
type control struct {
	listener net.Listener
	path     string
	address  controlAddress
}

type controlAddress struct {
	URL string `json:"url"`
	// Token keeps out web pages and other users of the computer.
	Token string `json:"token"`
}

const failedStatus = http.StatusUnprocessableEntity

var errNotRunning = errors.New("asynk is not running in this folder. Start it in the background: asynk --manual")

func controlPath(dir string) string { return filepath.Join(dir, ".asynk", "control.json") }

func openControl(configDir string) (*control, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	token := make([]byte, 16)
	_, _ = rand.Read(token) // never fails
	c := &control{listener, controlPath(configDir), controlAddress{"http://" + listener.Addr().String(), hex.EncodeToString(token)}}
	if err := c.writeAddress(); err != nil {
		_ = listener.Close()
		return nil, err
	}
	return c, nil
}

func (c *control) writeAddress() error {
	dir := filepath.Dir(c.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("*\n"), 0o600); err != nil {
		return err
	}
	data, err := json.Marshal(c.address)
	if err != nil {
		return err
	}
	return os.WriteFile(c.path, data, 0o600)
}

func (c *control) close() {
	_ = c.listener.Close()
	// Another asynk in this folder may have replaced the address
	if address, err := readControlAddress(c.path); err == nil && address == c.address {
		_ = os.Remove(c.path)
	}
}

func readControlAddress(path string) (address controlAddress, err error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return address, err
	}
	return address, json.Unmarshal(data, &address)
}

func (c *control) serve(runner *Runner) {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /build", func(w http.ResponseWriter, _ *http.Request) {
		report, ok := runner.Build()
		if !ok {
			w.WriteHeader(failedStatus)
		}
		_, _ = fmt.Fprintln(w, report)
	})
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, runner.Status())
	})
	mux.HandleFunc("GET /logs", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		filter := logFilter{task: query.Get("task"), errors: query.Has("errors"), currentRun: query.Has("since-build")}
		if _, known := runner.Config.Tasks[filter.task]; !known && filter.task != "" {
			http.Error(w, "There is no task "+filter.task, failedStatus)
			return
		}
		var err error
		if filter.limit, err = strconv.Atoi(query.Get("n")); err != nil {
			http.Error(w, "n is not a number", failedStatus)
			return
		}
		if pattern := query.Get("grep"); pattern != "" {
			if filter.grep, err = regexp.Compile("(?i)" + pattern); err != nil {
				http.Error(w, err.Error(), failedStatus)
				return
			}
		}
		entries, omitted := runner.logs.entries(filter)
		if omitted > 0 {
			_, _ = fmt.Fprintf(w, "(%d earlier, show more with -n)\n", omitted)
		}
		if len(entries) == 0 {
			entries = []string{"No matching log lines"}
		}
		_, _ = fmt.Fprintln(w, strings.Join(entries, "\n"))
	})

	authorization := []byte("Bearer " + c.address.Token)
	_ = http.Serve(c.listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), authorization) != 1 {
			http.Error(w, "Unauthorized", http.StatusUnauthorized)
			return
		}
		mux.ServeHTTP(w, r)
	}))
}

// buildOnEnter builds whenever a line comes from in.
func buildOnEnter(in io.Reader, runner *Runner) {
	for lines := bufio.NewScanner(in); lines.Scan(); {
		report, _ := runner.Build()
		fmt.Println(report)
	}
}

// runCommand runs asynk build, status or logs in the asynk of dir or a folder
// above it, and returns the exit code.
func runCommand(dir string, args []string, out, errOut io.Writer) int {
	flags := flag.NewFlagSet("asynk "+args[0], flag.ContinueOnError)
	flags.SetOutput(errOut)
	method, query := http.MethodGet, url.Values{}
	switch args[0] {
	case "build":
		method = http.MethodPost
	case "logs":
		task := flags.String("task", "", "only this task")
		grep := flags.String("grep", "", "only entries that match this regular expression, in any case")
		onlyErrors := flags.Bool("errors", false, "only entries that look like errors")
		sinceBuild := flags.Bool("since-build", false, "only what each task wrote since its latest start")
		n := flags.Int("n", 50, "at most this many of the latest entries, 0 for all")
		if flags.Parse(args[1:]) != nil {
			return 2
		}
		query = url.Values{"task": {*task}, "grep": {*grep}, "n": {strconv.Itoa(*n)}}
		if *onlyErrors {
			query.Set("errors", "")
		}
		if *sinceBuild {
			query.Set("since-build", "")
		}
	}
	if !flags.Parsed() && flags.Parse(args[1:]) != nil {
		return 2
	}
	if flags.NArg() > 0 {
		_, _ = fmt.Fprintf(errOut, "asynk %s does not take %q\n", args[0], flags.Arg(0))
		return 2
	}

	response, err := request(dir, method, "/"+args[0]+"?"+query.Encode())
	if err != nil {
		_, _ = fmt.Fprintln(errOut, err)
		return 1
	}
	defer func() { _ = response.Body.Close() }()
	if _, err := io.Copy(out, response.Body); err != nil || response.StatusCode != http.StatusOK {
		return 1
	}
	return 0
}

// request waits a moment for an asynk that is just starting.
func request(dir, method, path string) (*http.Response, error) {
	for deadline := time.Now().Add(2 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		if address, ok := findControl(dir); ok {
			r, err := http.NewRequest(method, address.URL+path, nil)
			if err != nil {
				return nil, err
			}
			r.Header.Set("Authorization", "Bearer "+address.Token)
			response, err := http.DefaultClient.Do(r)
			switch {
			case err == nil && response.StatusCode != http.StatusUnauthorized:
				return response, nil
			case err == nil: // another program has the port now
				_ = response.Body.Close()
			case !isDialError(err):
				return nil, fmt.Errorf("asynk stopped before it answered: %w", err)
			}
		}
		if time.Now().After(deadline) {
			return nil, errNotRunning
		}
	}
}

func isDialError(err error) bool {
	var op *net.OpError
	return errors.As(err, &op) && op.Op == "dial"
}

func findControl(dir string) (controlAddress, bool) {
	for {
		if address, err := readControlAddress(controlPath(dir)); err == nil {
			return address, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return controlAddress{}, false
		}
		dir = parent
	}
}
