package insitu

import (
	"context"
	"errors"
	"fmt"
	"time"
)

type entryOutcome struct {
	result ExecutionResult
	err    error
	die    bool
}

// TaskObserver receives task lifecycle events. Parallel waves may call an
// observer concurrently; implementations must synchronize shared state.
type TaskObserver interface {
	TaskStarted(Task) error
	TaskFinished(TaskResult) error
}

// ExecutionOptions overrides task timeout or the error policy for a wave.
type ExecutionOptions struct {
	Timeout    time.Duration
	DieOnError *bool
	Verbose    bool
}

// ResolveTask returns an available task or an actionable offline error.
func (p *Project) ResolveTask(id string) (Task, error) {
	if p == nil {
		return Task{}, errors.New("project is nil")
	}
	if source, missing := p.Unavailable[id]; missing {
		return Task{}, fmt.Errorf("task %q requires unavailable %s; run fetch or fetch --sync", id, source)
	}
	task, exists := p.Tasks[id]
	if !exists {
		if p.unknownRemote {
			return Task{}, fmt.Errorf("task %q is unknown and remote inventories are unlocked; run fetch", id)
		}
		return Task{}, fmt.Errorf("unknown task %q", id)
	}
	return task, nil
}

// SelectedTasks resolves every task in named waves before any execution.
func (p *Project) SelectedTasks(names ...string) ([]Task, error) {
	if p == nil {
		return nil, errors.New("project is nil")
	}
	var tasks []Task
	seen := make(map[string]bool)
	visiting := make(map[string]bool)
	var collect func(string) error
	collect = func(id string) error {
		if _, ok := p.Tasks[id]; ok {
			task, err := p.ResolveTask(id)
			if err != nil {
				return err
			}
			if !seen[id] {
				seen[id] = true
				tasks = append(tasks, task)
			}
			return nil
		}
		wave, ok := p.Waves[id]
		if !ok {
			return fmt.Errorf("unknown wave or task %q", id)
		}
		if visiting[id] {
			return fmt.Errorf("recursive wave inclusion involving %q", id)
		}
		visiting[id] = true
		defer delete(visiting, id)
		for _, entry := range wave.Entries {
			if err := collect(entry.ID); err != nil {
				return err
			}
		}
		return nil
	}
	for _, name := range names {
		if _, ok := p.Waves[name]; !ok {
			return nil, fmt.Errorf("unknown wave %q", name)
		}
		if err := collect(name); err != nil {
			return nil, err
		}
	}
	return tasks, nil
}

// RunTask executes one task independently in its inventory's working directory.
func RunTask(ctx context.Context, project *Project, taskID string) ExecutionResult {
	return RunTaskWithObserver(ctx, project, taskID, nil)
}

// RunTaskWithObserver executes a task and reports its lifecycle to observer.
func RunTaskWithObserver(ctx context.Context, project *Project, taskID string, observer TaskObserver) ExecutionResult {
	return RunTaskWithOptions(ctx, project, taskID, observer, ExecutionOptions{})
}

// RunTaskWithOptions executes one task with an optional timeout override.
func RunTaskWithOptions(ctx context.Context, project *Project, taskID string, observer TaskObserver, options ExecutionOptions) ExecutionResult {
	task, err := project.ResolveTask(taskID)
	if err != nil {
		return ExecutionResult{Failures: []error{err}}
	}
	if options.Timeout < 0 {
		return ExecutionResult{Failures: []error{errors.New("timeout must be greater than zero")}}
	}
	settings := withDefaults(mergeSettings(project.Defaults, taskSettings(task)))
	if options.Timeout != 0 {
		settings.Timeout = Duration(options.Timeout)
	}
	return runOneTask(ctx, project.Dir, task, settings, observer, options.Verbose)
}

// RunWaves executes named waves in argument order. A failed wave with effective
// die-on-error=true prevents later selected waves from starting.
func RunWaves(ctx context.Context, project *Project, names ...string) ExecutionResult {
	return RunWavesWithObserver(ctx, project, nil, names...)
}

// RunWavesWithObserver executes waves and reports task lifecycles to observer.
func RunWavesWithObserver(ctx context.Context, project *Project, observer TaskObserver, names ...string) ExecutionResult {
	return RunWavesWithOptions(ctx, project, observer, ExecutionOptions{}, names...)
}

// RunWavesWithOptions executes waves with an optional forced error policy.
func RunWavesWithOptions(ctx context.Context, project *Project, observer TaskObserver, options ExecutionOptions, names ...string) ExecutionResult {
	if _, err := project.SelectedTasks(names...); err != nil {
		return ExecutionResult{Failures: []error{err}}
	}
	result := ExecutionResult{}
	for _, name := range names {
		wave, exists := project.Waves[name]
		if !exists {
			result.Failures = append(result.Failures, fmt.Errorf("unknown wave %q", name))
			break
		}
		settings := withDefaults(mergeSettings(project.Defaults, wave.Settings))
		if options.DieOnError != nil {
			settings.DieOnError = options.DieOnError
		}
		waveResult := runWave(ctx, project, wave, settings, observer, options)
		result.Tasks = append(result.Tasks, waveResult.Tasks...)
		result.Failures = append(result.Failures, waveResult.Failures...)
		if waveResult.Failed() && *settings.DieOnError {
			break
		}
	}
	return result
}

func runOneTask(ctx context.Context, dir string, task Task, settings Settings, observer TaskObserver, verbose bool) ExecutionResult {
	if observer != nil {
		if err := observer.TaskStarted(task); err != nil {
			return ExecutionResult{Failures: []error{fmt.Errorf("observe start of task %q: %w", task.ID, err)}}
		}
	}
	outcome := runCommand(ctx, dir, task, settings, verbose)
	result := ExecutionResult{Tasks: []TaskResult{outcome}}
	if outcome.Err != nil {
		result.Failures = append(result.Failures, outcome.Err)
	}
	if observer != nil {
		if err := observer.TaskFinished(outcome); err != nil {
			result.Failures = append(result.Failures, fmt.Errorf("observe completion of task %q: %w", task.ID, err))
		}
	}
	return result
}

func runWave(ctx context.Context, project *Project, wave Wave, settings Settings, observer TaskObserver, options ExecutionOptions) ExecutionResult {
	count := len(wave.Entries)
	outcomes := make([]entryOutcome, count)
	done := make([]bool, count)
	started := make([]bool, count)
	running := 0
	stopped := false
	completed := 0
	type completedEntry struct {
		index   int
		outcome entryOutcome
	}
	ready := func(index int) bool {
		for _, need := range wave.Entries[index].Needs {
			found := false
			for siblingIndex, sibling := range wave.Entries {
				if sibling.ID == need {
					found = done[siblingIndex]
					break
				}
			}
			if !found {
				return false
			}
		}
		return true
	}
	run := func(index int) entryOutcome {
		entry := wave.Entries[index]
		parent := settings
		if task, ok := project.Tasks[entry.ID]; ok {
			effective := mergeSettings(parent, taskSettings(task))
			effective = withDefaults(mergeSettings(effective, entrySettings(entry)))
			if options.DieOnError != nil {
				effective.DieOnError = options.DieOnError
			}
			result := runOneTask(ctx, project.Dir, task, effective, observer, options.Verbose)
			return entryOutcome{result: result, err: result.Error(), die: *effective.DieOnError}
		}
		nested, ok := project.Waves[entry.ID]
		if !ok {
			err := fmt.Errorf("wave %q entry %q is not defined", wave.ID, entry.ID)
			return entryOutcome{err: err, die: true, result: ExecutionResult{Failures: []error{err}}}
		}
		effective := mergeSettings(parent, nested.Settings)
		effective = withDefaults(mergeSettings(effective, entrySettings(entry)))
		if options.DieOnError != nil {
			effective.DieOnError = options.DieOnError
		}
		result := runWave(ctx, project, nested, effective, observer, options)
		return entryOutcome{result: result, err: result.Error(), die: *effective.DieOnError}
	}

	completedEntries := make(chan completedEntry, count)
	for completed < count {
		scheduled := false
		if !stopped {
			parallel := settings.Parallel == nil || *settings.Parallel
			for i := 0; i < count; i++ {
				if started[i] || !ready(i) {
					continue
				}
				if !parallel && running > 0 {
					break
				}
				running++
				started[i] = true
				scheduled = true
				go func(index int) { completedEntries <- completedEntry{index: index, outcome: run(index)} }(i)
				if !parallel {
					break
				}
			}
		}
		if running == 0 {
			if stopped || completed == count {
				break
			}
			if !scheduled {
				// Graph validation prevents this; keep a guard for manually built Projects.
				result := ExecutionResult{Failures: []error{fmt.Errorf("wave %q has no schedulable entries", wave.ID)}}
				return result
			}
			continue
		}
		item := <-completedEntries
		running--
		done[item.index] = true
		completed++
		outcomes[item.index] = item.outcome
		if item.outcome.err != nil && item.outcome.die {
			stopped = true
		}
	}

	result := ExecutionResult{}
	for _, outcome := range outcomes {
		result.Tasks = append(result.Tasks, outcome.result.Tasks...)
		result.Failures = append(result.Failures, outcome.result.Failures...)
	}
	return result
}

// RunWaves executes waves on a loaded project.
func (p *Project) RunWaves(ctx context.Context, names ...string) ExecutionResult {
	return RunWaves(ctx, p, names...)
}

// RunTask executes one task on a loaded project.
func (p *Project) RunTask(ctx context.Context, taskID string) ExecutionResult {
	return RunTask(ctx, p, taskID)
}
