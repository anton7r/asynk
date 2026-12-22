package main

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anton7r/asynk/config"
	"github.com/anton7r/asynk/watcher"
)

const (
	// eventDelay is how long the system may take to report an edited file.
	eventDelay = 100 * time.Millisecond
	// quietTime without activity means that a build has caused all it will.
	// shortcut: a busy system may report a built file later, raise it then
	quietTime = 250 * time.Millisecond
)

type runState string

const (
	runStateRunning runState = "running"
	runStateDone    runState = "done"
	runStateFailed  runState = "failed"
)

type taskRun struct {
	state    runState
	runs     int
	started  time.Time
	finished time.Time
}

// buildState is what asynk build and asynk status need to know about the tasks.
type buildState struct {
	buildMu sync.Mutex // one build at a time

	mu     sync.Mutex
	manual bool
	open   bool // changes run tasks although manual, as during a build
	held   map[string]watcher.AggregatedEvent
	tasks  map[string]*taskRun

	starting     atomic.Int32 // tasks about to start, maybe waiting for the old run to exit
	lastActivity atomic.Int64
}

func (s *buildState) active() { s.lastActivity.Store(time.Now().UnixNano()) }

func (s *buildState) taskStarted(taskID string) {
	s.active()
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.tasks[taskID]
	if run == nil {
		run = &taskRun{}
		s.tasks[taskID] = run
	}
	run.state, run.started = runStateRunning, time.Now()
	run.runs++
}

func (s *buildState) taskFinished(taskID string, errored bool) {
	s.active()
	s.mu.Lock()
	defer s.mu.Unlock()
	run := s.tasks[taskID]
	if run == nil { // failed before it started
		run = &taskRun{started: time.Now()}
		s.tasks[taskID] = run
	}
	run.state, run.finished = runStateDone, time.Now()
	if errored {
		run.state = runStateFailed
	}
}

// onWatchedChange runs the tasks of changed files, or in manual mode keeps the
// changes for the next Build.
func (runner *Runner) onWatchedChange(events map[string]watcher.AggregatedEvent) {
	s := &runner.build
	s.active()
	if len(runner.filterRunningTasks(runner.findTasksAffectedByFileChanges(events))) == 0 {
		return
	}

	s.mu.Lock()
	if !s.manual || s.open {
		s.mu.Unlock()
		runner.onFileChange(events)
		return
	}
	first := len(s.held) == 0
	for dir, event := range events {
		held, ok := s.held[dir]
		if !ok {
			s.held[dir] = event
			continue
		}
		for file, updated := range event.Files {
			held.Files[file] = updated
		}
		for taskID := range event.Tasks {
			held.Tasks[taskID] = true
		}
	}
	s.mu.Unlock()
	if first {
		fmt.Println("Files changed. Press Enter or run `asynk build` to build them.")
	}
}

// Build runs the tasks of all changes so far, or those that failed when
// nothing changed, and waits until everything has finished and is ready.
func (runner *Runner) Build() (report string, ok bool) {
	s := &runner.build
	s.buildMu.Lock()
	defer s.buildMu.Unlock()
	start := time.Now()

	time.Sleep(eventDelay)
	if runner.watch != nil {
		runner.watch.Flush()
	}
	s.mu.Lock()
	s.open = true
	held := s.held
	s.held = make(map[string]watcher.AggregatedEvent)
	s.mu.Unlock()

	if len(held) > 0 {
		runner.onFileChange(held)
	}
	if runner.settled() {
		runner.retryFailedTasks()
	}
	for !runner.settled() || time.Now().UnixNano()-s.lastActivity.Load() < int64(quietTime) {
		time.Sleep(20 * time.Millisecond)
	}

	s.mu.Lock()
	s.open = false
	s.mu.Unlock()
	return runner.buildReport(start)
}

// settled tells whether no task is building, starting or getting ready. Tasks
// that still wait for a failed one do not count.
func (runner *Runner) settled() bool {
	if runner.build.starting.Load() > 0 || runner.watch != nil && runner.watch.Pending() {
		return false
	}
	runner.readinessMutex.Lock()
	polling := len(runner.readinessPollers)
	runner.readinessMutex.Unlock()
	if polling > 0 {
		return false
	}
	runner.build.mu.Lock()
	defer runner.build.mu.Unlock()
	for taskID, run := range runner.build.tasks {
		if run.state == runStateRunning && runner.Config.Tasks[taskID].Type != config.TaskType_Continuous {
			return false
		}
	}
	return true
}

func (runner *Runner) retryFailedTasks() {
	runner.build.mu.Lock()
	failed := map[string]*SchedulableTask{}
	for taskID, run := range runner.build.tasks {
		if runner.runFailed(taskID, run) {
			failed[taskID] = &SchedulableTask{TaskConfiguration: runner.Config.Tasks[taskID], StartCause: TaskStartCauseFile}
		}
	}
	runner.build.mu.Unlock()
	if len(failed) == 0 {
		return
	}
	runner.filterUnchangedRebuildInputs(failed) // only notes the inputs of this run
	runner.scheduleTasksFromSchedulableMap(failed)
	runner.startScheduledTasks()
}

// runFailed also counts a continuous task that ended, for whatever reason.
func (runner *Runner) runFailed(taskID string, run *taskRun) bool {
	continuous := runner.Config.Tasks[taskID].Type == config.TaskType_Continuous
	return run.state == runStateFailed || continuous && (run.state == runStateDone || !runner.becameReady(taskID))
}

// becameReady is false once a task's readiness check has given up.
func (runner *Runner) becameReady(taskID string) bool {
	if runner.Config.Tasks[taskID].Readiness == nil || runner.providerReadinessReady(taskID) {
		return true
	}
	runner.readinessMutex.Lock()
	defer runner.readinessMutex.Unlock()
	return runner.readinessPollers[taskID] != nil
}

func (runner *Runner) sortedRuns() []string {
	ids := make([]string, 0, len(runner.build.tasks))
	for id := range runner.build.tasks {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

func (runner *Runner) buildReport(start time.Time) (string, bool) {
	s := &runner.build
	s.mu.Lock()
	defer s.mu.Unlock()

	var ran, failed, running, stale []string
	for _, id := range runner.sortedRuns() {
		run := s.tasks[id]
		switch {
		case runner.runFailed(id, run):
			failed = append(failed, id)
		case run.state == runStateRunning:
			running = append(running, id+" is "+runner.runningAs(id))
			if run.started.Before(start) {
				stale = append(stale, id)
			}
		case run.started.After(start):
			ran = append(ran, fmt.Sprintf("%s %.1fs", id, run.finished.Sub(run.started).Seconds()))
		}
	}

	var out strings.Builder
	for _, id := range failed {
		why := "failed"
		if s.tasks[id].state == runStateRunning {
			why = "runs but did not become ready"
		} else if runner.Config.Tasks[id].Type == config.TaskType_Continuous {
			why = "stopped"
		}
		fmt.Fprintf(&out, "%s %s:\n", id, why)
		lines, omitted := runner.logs.entries(logFilter{task: id, currentRun: true, limit: 40})
		if omitted > 0 {
			fmt.Fprintf(&out, "(%d earlier lines: asynk logs --task %s --since-build -n 0)\n", omitted, id)
		}
		fmt.Fprintln(&out, strings.Join(lines, "\n"))
	}
	if len(ran) > 0 {
		fmt.Fprintf(&out, "Built: %s. ", strings.Join(ran, ", "))
	} else if len(failed) == 0 {
		fmt.Fprint(&out, "Nothing to build. ")
	}
	if len(failed) > 0 && len(stale) > 0 {
		fmt.Fprintf(&out, "Still running from before this build: %s.", strings.Join(stale, ", "))
	} else if len(running) > 0 {
		fmt.Fprintf(&out, "%s.", strings.Join(running, ", "))
	}
	return strings.TrimSpace(out.String()), len(failed) == 0
}

func (runner *Runner) runningAs(taskID string) string {
	if runner.Config.Tasks[taskID].Readiness == nil {
		return "running"
	}
	if runner.providerReadinessReady(taskID) {
		return "ready"
	}
	return "starting"
}

// Status describes the tasks and the changes that wait for a build.
func (runner *Runner) Status() string {
	s := &runner.build
	settled := runner.settled()
	s.mu.Lock()
	defer s.mu.Unlock()

	var out strings.Builder
	var held []string
	for _, event := range s.held {
		for file := range event.Files {
			held = append(held, file)
		}
	}
	slices.Sort(held)
	switch {
	case len(held) > 0:
		shown := held[:min(len(held), 10)]
		fmt.Fprintf(&out, "Not up to date: %d changed files wait for asynk build: %s", len(held), strings.Join(shown, ", "))
		if len(held) > len(shown) {
			fmt.Fprint(&out, ", ...")
		}
		fmt.Fprintln(&out)
	case !settled:
		fmt.Fprintln(&out, "Building")
	case slices.ContainsFunc(runner.sortedRuns(), func(id string) bool { return runner.runFailed(id, s.tasks[id]) }):
		fmt.Fprintln(&out, "Not up to date: the last build failed")
	default:
		fmt.Fprintln(&out, "All changes are built")
	}

	for _, id := range runner.sortedRuns() {
		run := s.tasks[id]
		fmt.Fprintf(&out, "%s: ", id)
		switch {
		case run.state == runStateRunning && runner.becameReady(id):
			fmt.Fprintf(&out, "%s for %s", runner.runningAs(id), time.Since(run.started).Round(time.Second))
		case run.state == runStateRunning:
			fmt.Fprint(&out, "runs but did not become ready")
		case runner.runFailed(id, run):
			fmt.Fprintf(&out, "FAILED %s ago, see asynk logs --task %s --since-build", time.Since(run.finished).Round(time.Second), id)
		default:
			fmt.Fprintf(&out, "done in %.1fs, %s ago", run.finished.Sub(run.started).Seconds(), time.Since(run.finished).Round(time.Second))
		}
		fmt.Fprintf(&out, " (%d runs)\n", run.runs)
	}
	return out.String()
}
