package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRunLockKeepsOtherCommandsAvailable(t *testing.T) {
	temp := t.TempDir()
	binary := filepath.Join(temp, "reviewctl")
	build := exec.Command("go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, output)
	}
	fakeBin := installProcessHelpers(t, temp)
	configHome := filepath.Join(temp, "config")
	if err := os.MkdirAll(filepath.Join(configHome, "reviewctl"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := "harness: codex\npublish: true\ntrusted_authors: [alice]\nrepositories:\n" +
		"  - provider: github\n    repository: acme/service\n"
	if err := os.WriteFile(filepath.Join(configHome, "reviewctl", "config.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(temp, "discovery-ready")
	release := filepath.Join(temp, "discovery-release")
	env := append(os.Environ(),
		"GO_WANT_REVIEWCTL_HELPER=1",
		"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"XDG_CONFIG_HOME="+configHome,
		"XDG_STATE_HOME="+filepath.Join(temp, "state"),
		"XDG_RUNTIME_DIR="+filepath.Join(temp, "runtime"),
		"REVIEWCTL_FAKE_DISCOVERY_READY="+ready,
		"REVIEWCTL_FAKE_DISCOVERY_RELEASE="+release,
	)
	first := exec.Command(binary, "--json", "run")
	first.Env = env
	var firstStdout, firstStderr bytes.Buffer
	first.Stdout, first.Stderr = &firstStdout, &firstStderr
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	waitForPath(t, ready)

	competing := runCLI(t, env, binary, "--json", "run")
	if competing.exitCode != 0 || competing.stderr != "" || competing.object["status"] != "already_running" {
		t.Fatalf("competing run = %+v", competing)
	}
	producer := runCLI(t, env, binary, "--json", "review", "https://github.com/acme/service/pull/8")
	if producer.exitCode != 0 || producer.stderr != "" || producer.object["status"] != "queued" {
		t.Fatalf("producer = %+v", producer)
	}
	status := runCLI(t, env, binary, "--json", "status")
	if status.exitCode != 0 || status.stderr != "" || status.object["run_active"] != true {
		t.Fatalf("active status = %+v", status)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := first.Wait(); err == nil {
		t.Fatalf("first run unexpectedly succeeded: stdout=%q stderr=%q", firstStdout.String(), firstStderr.String())
	}
	status = runCLI(t, env, binary, "--json", "status")
	if status.object["run_active"] != false {
		t.Fatalf("idle status = %+v", status)
	}
}

func TestAttemptTimeoutKillsCodexDescendantAndRetainsQueue(t *testing.T) {
	testInterruptedAttempt(t, 10*time.Second, false, false, "attempt_timeout")
}

func TestAttemptTimeoutBoundsPreCodexDescendant(t *testing.T) {
	testInterruptedAttempt(t, 10*time.Second, false, true, "apm_failed")
}

func TestRawGitHubCommandsCleanNonzeroDescendants(t *testing.T) {
	for _, target := range []string{"view", "login"} {
		t.Run(target, func(t *testing.T) {
			temp := t.TempDir()
			fakeBin := installProcessHelpers(t, temp)
			self, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ready := filepath.Join(temp, "gh-ready")
			heartbeatPath := filepath.Join(temp, "gh-descendant-heartbeat")
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			command := exec.CommandContext(ctx, self, "-test.run=TestRawGitHubCommandProcess")
			command.Env = append(os.Environ(),
				"GO_WANT_REVIEWCTL_HELPER=1",
				"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"REVIEWCTL_FAKE_RAW_GITHUB_TARGET="+target,
				"REVIEWCTL_FAKE_RAW_GITHUB_READY="+ready,
				"REVIEWCTL_FAKE_DESCENDANT_SURVIVED="+heartbeatPath,
			)
			var output bytes.Buffer
			command.Stdout, command.Stderr = &output, &output
			started := time.Now()
			if err := command.Start(); err != nil {
				t.Fatal(err)
			}
			waitForPath(t, ready)
			waitForPath(t, heartbeatPath)
			pidData, err := os.ReadFile(ready)
			if err != nil {
				t.Fatal(err)
			}
			descendantPID, err := strconv.Atoi(strings.TrimSpace(string(pidData)))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = syscall.Kill(descendantPID, syscall.SIGKILL) })
			if err := command.Wait(); err != nil {
				t.Fatalf("raw GitHub command process failed: %v\n%s", err, output.Bytes())
			}
			if ctx.Err() != nil || time.Since(started) >= 8*time.Second {
				t.Fatalf("raw GitHub command was not bounded: elapsed=%s context=%v", time.Since(started), ctx.Err())
			}
			heartbeat, err := os.ReadFile(heartbeatPath)
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(300 * time.Millisecond)
			after, err := os.ReadFile(heartbeatPath)
			if err != nil || !bytes.Equal(heartbeat, after) {
				t.Fatalf("raw GitHub descendant survived cleanup: before=%q after=%q err=%v", heartbeat, after, err)
			}
		})
	}
}

func TestCancellationKillsCodexDescendantAndRetainsQueue(t *testing.T) {
	testInterruptedAttempt(t, 30*time.Second, true, false, "attempt_canceled")
}

func TestCodexDescriptorLeakIsBounded(t *testing.T) {
	testCodexDescriptorLeak(t, false, "codex_failed")
}

func TestCodexDescriptorLeakCleanupSurvivesCancellation(t *testing.T) {
	testCodexDescriptorLeak(t, true, "attempt_canceled")
}

func testCodexDescriptorLeak(t *testing.T, cancelDuringWait bool, wantCode string) {
	t.Helper()
	temp := t.TempDir()
	binary := filepath.Join(temp, "reviewctl")
	build := exec.Command("go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, output)
	}
	fakeBin := installProcessHelpers(t, temp)
	configHome := filepath.Join(temp, "config")
	if err := os.MkdirAll(filepath.Join(configHome, "reviewctl"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := "harness: codex\npublish: true\nattempt_timeout: 30s\ntrusted_authors: [\"dependabot[bot]\"]\n" +
		"repositories:\n  - provider: github\n    repository: acme/service\n"
	if err := os.WriteFile(filepath.Join(configHome, "reviewctl", "config.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(temp, "codex-leak-ready")
	leaderExited := filepath.Join(temp, "codex-leader-exited")
	heartbeatPath := filepath.Join(temp, "descendant-heartbeat")
	env := append(os.Environ(),
		"GO_WANT_REVIEWCTL_HELPER=1",
		"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"XDG_CONFIG_HOME="+configHome,
		"XDG_STATE_HOME="+filepath.Join(temp, "state"),
		"XDG_RUNTIME_DIR="+filepath.Join(temp, "runtime"),
		"REVIEWCTL_FAKE_GIT_STATE="+filepath.Join(temp, "git-fetch"),
		"REVIEWCTL_FAKE_CODEX_LEAK_READY="+ready,
		"REVIEWCTL_FAKE_CODEX_LEADER_EXITED="+leaderExited,
		"REVIEWCTL_FAKE_DESCENDANT_SURVIVED="+heartbeatPath,
	)
	if queued := runCLI(t, env, binary, "--json", "review", "https://github.com/acme/service/pull/7"); queued.exitCode != 0 {
		t.Fatalf("enqueue = %+v", queued)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, binary, "--json", "run")
	command.Env = env
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	started := time.Now()
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	waitForPath(t, ready)
	waitForPath(t, heartbeatPath)
	readyData, err := os.ReadFile(ready)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(strings.TrimSpace(string(readyData)), "\n")
	if len(parts) != 2 {
		t.Fatalf("ready data = %q", readyData)
	}
	groupID, err := strconv.Atoi(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(-groupID, syscall.SIGKILL) })
	if cancelDuringWait {
		waitForPath(t, leaderExited)
		if err := command.Process.Signal(os.Interrupt); err != nil {
			t.Fatal(err)
		}
	}
	err = command.Wait()
	if ctx.Err() != nil {
		t.Fatalf("run exceeded the outer bound: %v", ctx.Err())
	}
	if time.Since(started) >= 15*time.Second {
		t.Fatalf("run was not bounded: %s", time.Since(started))
	}
	var exitError *exec.ExitError
	if !errors.As(err, &exitError) || exitError.ExitCode() != 1 || stderr.String() != "" {
		t.Fatalf("run err=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}
	var result map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	results := result["results"].([]any)
	if len(results) != 1 || results[0].(map[string]any)["error"].(map[string]any)["code"] != wantCode {
		t.Fatalf("run result = %#v", result)
	}
	if _, err := os.Stat(parts[0]); !os.IsNotExist(err) {
		t.Fatalf("attempt workspace was not removed: %v", err)
	}
	store, err := OpenStore(filepath.Join(temp, "state", "reviewctl", "reviewctl.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	queue, history, statusError := store.Status(context.Background(), 1)
	if statusError != nil || len(queue) != 1 || len(history) != 1 ||
		history[0].ErrorCode != wantCode || len(history[0].ErrorMessage) > 512 {
		t.Fatalf("queue=%+v history=%+v status_err=%v", queue, history, statusError)
	}
	heartbeat, err := os.ReadFile(heartbeatPath)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	after, err := os.ReadFile(heartbeatPath)
	if err != nil || !bytes.Equal(heartbeat, after) {
		t.Fatalf("Codex descendant survived WaitDelay cleanup: before=%q after=%q err=%v", heartbeat, after, err)
	}
}

func testInterruptedAttempt(t *testing.T, timeout time.Duration, cancelRun, preCodex bool, wantCode string) {
	t.Helper()
	temp := t.TempDir()
	binary := filepath.Join(temp, "reviewctl")
	build := exec.Command("go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, output)
	}
	fakeBin := installProcessHelpers(t, temp)
	configHome := filepath.Join(temp, "config")
	if err := os.MkdirAll(filepath.Join(configHome, "reviewctl"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf("harness: codex\npublish: true\nattempt_timeout: %s\ntrusted_authors: [\"dependabot[bot]\"]\nrepositories:\n  - provider: github\n    repository: acme/service\n", timeout)
	if err := os.WriteFile(filepath.Join(configHome, "reviewctl", "config.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	ready := filepath.Join(temp, "codex-ready")
	survived := filepath.Join(temp, "descendant-survived")
	readyEnvironment := "REVIEWCTL_FAKE_CODEX_READY=" + ready
	if preCodex {
		readyEnvironment = "REVIEWCTL_FAKE_APM_READY=" + ready
	}
	env := append(os.Environ(),
		"GO_WANT_REVIEWCTL_HELPER=1",
		"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"XDG_CONFIG_HOME="+configHome,
		"XDG_STATE_HOME="+filepath.Join(temp, "state"),
		"XDG_RUNTIME_DIR="+filepath.Join(temp, "runtime"),
		"REVIEWCTL_FAKE_GIT_STATE="+filepath.Join(temp, "git-fetch"),
		readyEnvironment,
		"REVIEWCTL_FAKE_DESCENDANT_SURVIVED="+survived,
	)
	queued := runCLI(t, env, binary, "--json", "review", "https://github.com/acme/service/pull/7")
	if queued.exitCode != 0 {
		t.Fatalf("enqueue = %+v", queued)
	}
	outerContext, cancelOuter := context.WithTimeout(context.Background(), timeout+5*time.Second)
	defer cancelOuter()
	command := exec.CommandContext(outerContext, binary, "--json", "run")
	command.Env = env
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	started := time.Now()
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	waitForPath(t, ready)
	waitForPath(t, survived)
	workspaceData, err := os.ReadFile(ready)
	if err != nil {
		t.Fatal(err)
	}
	readyParts := strings.Split(strings.TrimSpace(string(workspaceData)), "\n")
	if readyParts[0] == "" || len(readyParts) > 2 {
		t.Fatalf("ready data = %q", workspaceData)
	}
	if len(readyParts) == 2 {
		descendantPID, err := strconv.Atoi(readyParts[1])
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = syscall.Kill(descendantPID, syscall.SIGKILL) })
	}
	if cancelRun {
		if err := command.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
	}
	err = command.Wait()
	if outerContext.Err() != nil {
		t.Fatalf("run exceeded the outer bound: %v", outerContext.Err())
	}
	if elapsed := time.Since(started); elapsed >= timeout+4*time.Second {
		t.Fatalf("run was not bounded: %s", elapsed)
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 || stderr.String() != "" {
		t.Fatalf("run err=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}
	var result map[string]any
	if err := json.Unmarshal(stdout.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	results, _ := result["results"].([]any)
	if len(results) != 1 || results[0].(map[string]any)["error"].(map[string]any)["code"] != wantCode {
		t.Fatalf("run result = %#v", result)
	}
	if _, err := os.Stat(readyParts[0]); !os.IsNotExist(err) {
		t.Fatalf("attempt workspace was not removed: %v", err)
	}
	store, err := OpenStore(filepath.Join(temp, "state", "reviewctl", "reviewctl.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	queue, history, _ := store.Status(context.Background(), 2)
	if len(queue) != 1 || len(history) != 1 || history[0].ErrorCode != wantCode || len(history[0].ErrorMessage) > 512 {
		t.Fatalf("queue=%+v history=%+v", queue, history)
	}
	if preCodex && history[0].ErrorMessage != "apm failed: exit status 75: " {
		t.Fatalf("APM failure message = %q", history[0].ErrorMessage)
	}
	heartbeat, err := os.ReadFile(survived)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	after, err := os.ReadFile(survived)
	if err != nil || !bytes.Equal(heartbeat, after) {
		t.Fatalf("external command descendant survived process-group termination: before=%q after=%q err=%v",
			heartbeat, after, err)
	}
}

func TestGitHubAccessChecksHaveIndependentTimeouts(t *testing.T) {
	temp := t.TempDir()
	fakeBin := installProcessHelpers(t, temp)
	t.Setenv("GO_WANT_REVIEWCTL_HELPER", "1")
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	// Two six-second repository lookups exceed a shared ten-second deadline.
	t.Setenv("REVIEWCTL_FAKE_GITHUB_DELAY", "6s")
	calls := filepath.Join(temp, "github-calls")
	t.Setenv("REVIEWCTL_FAKE_DOCTOR_GITHUB_CALLS", calls)
	cfg := Config{Repositories: []Repository{
		{Provider: "github", Repository: "acme/service"},
		{Provider: "github", Repository: "acme/other"},
	}}
	if err := checkGitHubAccess(cfg); err != nil {
		t.Fatalf("checkGitHubAccess(two repositories) = %v, want success", err)
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := string(data), "auth\nrepo:acme/service\nrepo:acme/other\n"; got != want {
		t.Errorf("GitHub doctor calls = %q, want %q", got, want)
	}
}

func TestGitHubAccessChecksCancelSlowCommands(t *testing.T) {
	for _, tc := range []struct{ name, args string }{
		{"authentication", "auth status"},
		{"repository", "repo view acme/service --json nameWithOwner"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeBin := installProcessHelpers(t, t.TempDir())
			t.Setenv("GO_WANT_REVIEWCTL_HELPER", "1")
			t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("REVIEWCTL_FAKE_GITHUB_DELAY", "12s")
			t.Setenv("REVIEWCTL_FAKE_GITHUB_DELAY_ARGS", tc.args)
			cfg := Config{Repositories: []Repository{{Provider: "github", Repository: "acme/service"}}}
			if err := checkGitHubAccess(cfg); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("checkGitHubAccess(slow %s) = %v, want context.DeadlineExceeded", tc.name, err)
			}
		})
	}
}

func TestDoctorReportsSequentialPrerequisites(t *testing.T) {
	temp := t.TempDir()
	binary := filepath.Join(temp, "reviewctl")
	build := exec.Command("go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, output)
	}
	fakeBin := installProcessHelpers(t, temp)
	configHome := filepath.Join(temp, "config")
	if err := os.MkdirAll(filepath.Join(configHome, "reviewctl"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := "harness: codex\npublish: true\ntrusted_authors: [alice]\nrepositories:\n" +
		"  - provider: github\n    repository: acme/service\n" +
		"  - provider: github\n    repository: acme/other\n"
	configFile := filepath.Join(configHome, "reviewctl", "config.yaml")
	if err := os.WriteFile(configFile, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(),
		"GO_WANT_REVIEWCTL_HELPER=1",
		"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"XDG_CONFIG_HOME="+configHome,
		"XDG_STATE_HOME="+filepath.Join(temp, "state"),
		"XDG_CACHE_HOME="+filepath.Join(temp, "cache"),
		"XDG_RUNTIME_DIR="+filepath.Join(temp, "runtime"),
		"REVIEWCTL_FAKE_DOCTOR_GITHUB_CALLS="+filepath.Join(temp, "github-calls"),
		"REVIEWCTL_FAKE_DOCTOR_CODEX_CALLS="+filepath.Join(temp, "codex-calls"),
	)
	result := runCLI(t, env, binary, "--json", "doctor")
	checks, _ := result.object["prerequisites"].([]any)
	wantNames := []string{"config", "github", "codex", "apm", "state", "paths"}
	if result.exitCode != 0 || result.stderr != "" || result.object["status"] != "success" ||
		len(checks) != len(wantNames) {
		t.Fatalf("doctor success = %+v", result)
	}
	for i, want := range wantNames {
		check := checks[i].(map[string]any)
		if check["prerequisite"] != want || check["ready"] != true {
			t.Fatalf("check %d = %#v", i, check)
		}
	}
	if digest, _ := checks[3].(map[string]any)["skill_digest"].(string); !strings.HasPrefix(digest, "sha256:") {
		t.Fatalf("APM doctor did not report the installed skill digest: %#v", checks[3])
	}
	githubCalls, err := os.ReadFile(filepath.Join(temp, "github-calls"))
	if err != nil || string(githubCalls) != "auth\nrepo:acme/service\nrepo:acme/other\n" {
		t.Fatalf("GitHub doctor calls = %q, err = %v", githubCalls, err)
	}
	codexCalls, err := os.ReadFile(filepath.Join(temp, "codex-calls"))
	if err != nil || string(codexCalls) != "login\nprobe\n" {
		t.Fatalf("Codex doctor calls = %q, err = %v", codexCalls, err)
	}
	warningEnv := append(append([]string{}, env...), "REVIEWCTL_FAKE_DOCTOR_CODEX_SIGNAL=warnings")
	warningResult := runCLI(t, warningEnv, binary, "--json", "doctor")
	if warningResult.exitCode != 0 || warningResult.stderr != "" || warningResult.object["status"] != "success" {
		t.Fatalf("doctor probe with warnings = %+v", warningResult)
	}
	for _, signal := range []string{"incompatible", "other-exit-one"} {
		t.Run(signal, func(t *testing.T) {
			calls := filepath.Join(temp, "codex-calls-"+signal)
			probeEnv := append(append([]string{}, env...),
				"REVIEWCTL_FAKE_DOCTOR_CODEX_CALLS="+calls,
				"REVIEWCTL_FAKE_DOCTOR_CODEX_SIGNAL="+signal,
			)
			result := runCLI(t, probeEnv, binary, "--json", "doctor")
			checks, _ := result.object["prerequisites"].([]any)
			codex := checks[2].(map[string]any)
			errorObject, _ := codex["error"].(map[string]any)
			if result.exitCode != 1 || result.stderr != "" || result.object["status"] != "failed" ||
				codex["ready"] != false || errorObject["code"] != "codex_failed" {
				t.Fatalf("doctor probe %s = %+v", signal, result)
			}
			data, err := os.ReadFile(calls)
			if err != nil || string(data) != "login\nprobe\n" {
				t.Fatalf("Codex doctor calls = %q, err = %v", data, err)
			}
		})
	}

	if err := os.WriteFile(configFile, []byte("not: valid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	stateHome := filepath.Join(temp, "blocked-state")
	runtimeHome := filepath.Join(temp, "blocked-runtime")
	if err := os.WriteFile(stateHome, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(runtimeHome, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	failingEnv := append(append([]string{}, env...),
		"XDG_STATE_HOME="+stateHome,
		"XDG_RUNTIME_DIR="+runtimeHome,
		"REVIEWCTL_FAKE_DOCTOR_GITHUB_FAIL=1",
		"REVIEWCTL_FAKE_DOCTOR_CODEX_FAIL=1",
		"REVIEWCTL_FAKE_DOCTOR_APM_FAIL=1",
	)
	result = runCLI(t, failingEnv, binary, "--json", "doctor")
	checks, _ = result.object["prerequisites"].([]any)
	if result.exitCode != 1 || result.stderr != "" || result.object["status"] != "failed" ||
		len(checks) != len(wantNames) {
		t.Fatalf("doctor failure = %+v", result)
	}
	for i, want := range wantNames {
		check := checks[i].(map[string]any)
		errorObject, _ := check["error"].(map[string]any)
		if check["prerequisite"] != want || check["ready"] != false || errorObject["code"] == "" ||
			len(errorObject["message"].(string)) > 512 {
			t.Fatalf("failed check %d = %#v", i, check)
		}
	}
	human := exec.Command(binary, "doctor")
	human.Env = failingEnv
	var stdout, stderr bytes.Buffer
	human.Stdout, human.Stderr = &stdout, &stderr
	if err := human.Run(); err == nil || stderr.String() != "" {
		t.Fatalf("human doctor err=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}
	for _, prerequisite := range wantNames {
		if !strings.Contains(stdout.String(), prerequisite+": failed") {
			t.Fatalf("human output does not identify %s: %q", prerequisite, stdout.String())
		}
	}
	invalid := runCLI(t, env, binary, "--json", "doctor", "extra")
	if invalid.exitCode != 2 || invalid.object["error"].(map[string]any)["code"] != "invalid_invocation" {
		t.Fatalf("invalid doctor = %+v", invalid)
	}
}

func TestDoctorMarksGitHubUnavailableWithoutValidConfig(t *testing.T) {
	temp := t.TempDir()
	binary := filepath.Join(temp, "reviewctl")
	build := exec.Command("go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, output)
	}
	fakeBin := installProcessHelpers(t, temp)
	for _, test := range []struct {
		name   string
		config string
	}{
		{name: "missing"},
		{name: "invalid", config: "not: valid\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			root := filepath.Join(temp, test.name)
			configHome := filepath.Join(root, "config")
			githubCalls := filepath.Join(root, "github-calls")
			if test.config != "" {
				if err := os.MkdirAll(filepath.Join(configHome, "reviewctl"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(configHome, "reviewctl", "config.yaml"), []byte(test.config), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			env := append(os.Environ(),
				"GO_WANT_REVIEWCTL_HELPER=1",
				"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
				"XDG_CONFIG_HOME="+configHome,
				"XDG_STATE_HOME="+filepath.Join(root, "state"),
				"XDG_CACHE_HOME="+filepath.Join(root, "cache"),
				"XDG_RUNTIME_DIR="+filepath.Join(root, "runtime"),
				"REVIEWCTL_FAKE_DOCTOR_GITHUB_CALLS="+githubCalls,
			)
			result := runCLI(t, env, binary, "--json", "doctor")
			if result.exitCode != 1 || result.stderr != "" || result.object["status"] != "failed" {
				t.Fatalf("doctor = %+v", result)
			}
			var configCheck, githubCheck map[string]any
			for _, raw := range result.object["prerequisites"].([]any) {
				check := raw.(map[string]any)
				switch check["prerequisite"] {
				case "config":
					configCheck = check
				case "github":
					githubCheck = check
				}
			}
			githubError, githubFailed := githubCheck["error"].(map[string]any)
			if configCheck["ready"] != false || githubCheck["ready"] != false || !githubFailed ||
				githubError["code"] != "config_unavailable" ||
				!strings.Contains(fmt.Sprint(githubError["message"]), "configured repository access was not checked") {
				t.Fatalf("config=%#v github=%#v", configCheck, githubCheck)
			}
			human := exec.Command(binary, "doctor")
			human.Env = env
			var stdout, stderr bytes.Buffer
			human.Stdout, human.Stderr = &stdout, &stderr
			if err := human.Run(); err == nil || stderr.String() != "" ||
				!strings.Contains(stdout.String(), "github: failed (config_unavailable):") ||
				!strings.Contains(stdout.String(), "configured repository access was not checked") {
				t.Fatalf("human doctor err=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
			}
			if _, err := os.Stat(githubCalls); !os.IsNotExist(err) {
				t.Fatalf("GitHub doctor commands ran without valid config: %v", err)
			}
		})
	}
}

func TestInstallLaunchdScript(t *testing.T) {
	temp := t.TempDir()
	home := filepath.Join(temp, "home")
	fakeBin := filepath.Join(temp, "bin")
	if err := os.MkdirAll(fakeBin, 0o700); err != nil {
		t.Fatal(err)
	}
	writeExecutable := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(fakeBin, name), []byte("#!/bin/sh\nset -eu\n"+body), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeExecutable("uname", "printf 'Darwin\\n'\n")
	writeExecutable("reviewctl", `
[ "$*" = "--json doctor" ]
printf '%s\n' "$*" >"$HOME/doctor.args"
env | sort >"$HOME/doctor.env"
`)
	for _, name := range []string{"gh", "codex", "apm"} {
		writeExecutable(name, "exit 0\n")
	}
	writeExecutable("plutil", `
[ "$1" = "-lint" ]
[ -f "$2" ]
printf '%s\n' "$*" >"$HOME/plutil.calls"
`)
	writeExecutable("launchctl", `
printf '%s\n' "$*" >>"$HOME/launchctl.calls"
case $1 in
print)
  [ -f "$HOME/launchctl.state" ] || exit 1
  cat "$HOME/launchctl.state"
  ;;
bootstrap)
  if [ -f "$HOME/bootstrap.fail" ]; then
    rm "$HOME/bootstrap.fail"
    exit 70
  fi
  ;;
esac
`)

	command := exec.Command("sh", "scripts/install-launchd.sh", "600")
	command.Env = []string{
		"HOME=" + home,
		"PATH=" + fakeBin + string(os.PathListSeparator) + "/usr/bin:/bin",
	}
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("install launchd: %v\n%s", err, output)
	}

	plist := filepath.Join(home, "Library", "LaunchAgents", "com.denifilatoff.reviewctl.plist")
	data, err := os.ReadFile(plist)
	if err != nil {
		t.Fatal(err)
	}
	wantJobPath := fakeBin + ":/usr/bin:/bin:/Applications/ChatGPT.app/Contents/Resources:/Applications/ChatGPT.app/Contents/Resources/codex-cli/CodexCLI.app/Contents/MacOS"
	wantFragments := []string{
		"<string>" + filepath.Join(fakeBin, "reviewctl") + "</string>",
		"<string>--json</string>",
		"<string>run</string>",
		"<integer>600</integer>",
		"<string>" + wantJobPath + "</string>",
		"<string>" + filepath.Join(home, ".config") + "</string>",
		"<string>" + filepath.Join(home, ".local", "state") + "</string>",
		"<string>" + filepath.Join(home, ".cache") + "</string>",
	}
	for _, fragment := range wantFragments {
		if !bytes.Contains(data, []byte(fragment)) {
			t.Fatalf("plist does not contain %q:\n%s", fragment, data)
		}
	}
	info, err := os.Stat(plist)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("plist mode = %v", info.Mode().Perm())
	}
	doctorEnv, err := os.ReadFile(filepath.Join(home, "doctor.env"))
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range []string{
		"HOME=" + home,
		"PATH=" + wantJobPath,
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_STATE_HOME=" + filepath.Join(home, ".local", "state"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"XDG_RUNTIME_DIR=" + filepath.Join(home, ".local", "state"),
	} {
		if !bytes.Contains(doctorEnv, []byte(entry+"\n")) {
			t.Fatalf("doctor environment does not contain %q:\n%s", entry, doctorEnv)
		}
	}
	calls, err := os.ReadFile(filepath.Join(home, "launchctl.calls"))
	if err != nil {
		t.Fatal(err)
	}
	service := fmt.Sprintf("gui/%d/com.denifilatoff.reviewctl", os.Getuid())
	wantCalls := fmt.Sprintf("print %s\nbootstrap gui/%d %s\nkickstart -k %s\n", service, os.Getuid(), plist, service)
	if string(calls) != wantCalls {
		t.Fatalf("launchctl calls = %q, want %q", calls, wantCalls)
	}

	previousPlist := []byte("previous plist\n")
	for _, test := range []struct {
		name  string
		input string
	}{
		{name: "no", input: "n\n"},
		{name: "default", input: "\n"},
		{name: "EOF"},
	} {
		t.Run("decline "+test.name, func(t *testing.T) {
			if err := os.WriteFile(plist, previousPlist, 0o600); err != nil {
				t.Fatal(err)
			}
			for _, path := range []string{
				filepath.Join(home, "launchctl.calls"),
				filepath.Join(home, "doctor.args"),
			} {
				if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
			}
			decline := exec.Command("sh", "scripts/install-launchd.sh", "900")
			decline.Env = command.Env
			decline.Stdin = strings.NewReader(test.input)
			output, err := decline.CombinedOutput()
			if err != nil || !strings.Contains(string(output), "Existing launchd configuration was kept") {
				t.Fatalf("decline replacement: err=%v output=%q", err, output)
			}
			data, err := os.ReadFile(plist)
			if err != nil || !bytes.Equal(data, previousPlist) {
				t.Fatalf("declined plist = %q, err = %v", data, err)
			}
			if _, err := os.Stat(filepath.Join(home, "doctor.args")); !os.IsNotExist(err) {
				t.Fatalf("doctor ran before replacement confirmation: %v", err)
			}
			if _, err := os.Stat(filepath.Join(home, "launchctl.calls")); !os.IsNotExist(err) {
				t.Fatalf("launchctl ran after replacement was declined: %v", err)
			}
		})
	}

	if err := os.WriteFile(filepath.Join(home, "launchctl.state"), []byte("state = not running\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, "bootstrap.fail"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	replace := exec.Command("sh", "scripts/install-launchd.sh", "900")
	replace.Env = command.Env
	replace.Stdin = strings.NewReader("y\n")
	output, err = replace.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "Replace it? [y/N]") {
		t.Fatalf("failed replacement: err=%v output=%q", err, output)
	}
	data, err = os.ReadFile(plist)
	if err != nil || !bytes.Contains(data, []byte("<integer>900</integer>")) {
		t.Fatalf("accepted replacement plist = %q, err = %v", data, err)
	}
	calls, err = os.ReadFile(filepath.Join(home, "launchctl.calls"))
	if err != nil {
		t.Fatal(err)
	}
	wantCalls = fmt.Sprintf("print %s\nbootout %s\nbootstrap gui/%d %s\n",
		service, service, os.Getuid(), plist)
	if string(calls) != wantCalls {
		t.Fatalf("accepted replacement launchctl calls = %q, want %q", calls, wantCalls)
	}

	invalid := exec.Command("sh", "scripts/install-launchd.sh", "0")
	invalid.Env = command.Env
	if output, err := invalid.CombinedOutput(); err == nil || !strings.Contains(string(output), "positive integer") {
		t.Fatalf("invalid interval: err=%v output=%q", err, output)
	}
}

func TestLaunchdSmokeScriptRunsAndCleansUp(t *testing.T) {
	if _, err := exec.LookPath("/usr/libexec/PlistBuddy"); err != nil {
		t.Skip("PlistBuddy is required for the macOS launchd smoke contract test")
	}
	temp := t.TempDir()
	binary := filepath.Join(temp, "reviewctl")
	build := exec.Command("go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, output)
	}
	fakeBin := filepath.Join(temp, "bin")
	if err := os.Mkdir(fakeBin, 0o700); err != nil {
		t.Fatal(err)
	}
	launchctl := `#!/bin/sh
set -eu
printf '%s\n' "$*" >>"$REVIEWCTL_LAUNCHD_TEST_CALLS"
case $1 in
bootstrap)
  printf '%s' "$3" >"$REVIEWCTL_LAUNCHD_TEST_STATE"
  ;;
kickstart)
  plist=$(cat "$REVIEWCTL_LAUNCHD_TEST_STATE")
  value() { /usr/libexec/PlistBuddy -c "Print :$1" "$plist"; }
  stdout=$(value StandardOutPath)
  stderr=$(value StandardErrorPath)
  if ! env PATH="$(value EnvironmentVariables:PATH)" \
    XDG_CONFIG_HOME="$(value EnvironmentVariables:XDG_CONFIG_HOME)" \
    XDG_STATE_HOME="$(value EnvironmentVariables:XDG_STATE_HOME)" \
    XDG_CACHE_HOME="$(value EnvironmentVariables:XDG_CACHE_HOME)" \
    XDG_RUNTIME_DIR="$(value EnvironmentVariables:XDG_RUNTIME_DIR)" \
    "$(value ProgramArguments:0)" "$(value ProgramArguments:1)" "$(value ProgramArguments:2)" \
    >"$stdout" 2>"$stderr"; then
    cat "$stdout" >&2
    cat "$stderr" >&2
    exit 1
  fi
  ;;
bootout)
  [ "${REVIEWCTL_LAUNCHD_TEST_BOOTOUT_FAIL:-}" != 1 ] || exit 70
  ;;
*) exit 64 ;;
esac
`
	if err := os.WriteFile(filepath.Join(fakeBin, "launchctl"), []byte(launchctl), 0o700); err != nil {
		t.Fatal(err)
	}
	temporaryDir := filepath.Join(temp, "tmp")
	if err := os.Mkdir(temporaryDir, 0o700); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(temp, "launchctl-calls")
	command := exec.Command("sh", "scripts/launchd-smoke.sh")
	command.Env = append(os.Environ(),
		"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"REVIEWCTL_BIN="+binary,
		"REVIEWCTL_LAUNCHD_TEST_CALLS="+calls,
		"REVIEWCTL_LAUNCHD_TEST_STATE="+filepath.Join(temp, "launchctl-state"),
		"TMPDIR="+temporaryDir,
	)
	output, err := command.CombinedOutput()
	if err != nil {
		callData, _ := os.ReadFile(calls)
		t.Fatalf("launchd smoke failed: %v\n%s\nlaunchctl calls:\n%s", err, output, callData)
	}
	if !strings.Contains(string(output), "launchd smoke passed: discovery_succeeded=1 queued=0 attempted=0") {
		t.Fatalf("launchd smoke output = %q", output)
	}
	data, err := os.ReadFile(calls)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "bootstrap gui/") ||
		!strings.HasPrefix(lines[1], "kickstart -k gui/") || !strings.HasPrefix(lines[2], "bootout gui/") {
		t.Fatalf("launchctl calls = %q", data)
	}
	entries, err := os.ReadDir(temporaryDir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("temporary data remains: entries=%v err=%v", entries, err)
	}

	t.Run("bootout failure", func(t *testing.T) {
		failureTemporaryDir := filepath.Join(temp, "failure-tmp")
		if err := os.Mkdir(failureTemporaryDir, 0o700); err != nil {
			t.Fatal(err)
		}
		command := exec.Command("sh", "scripts/launchd-smoke.sh")
		command.Env = append(os.Environ(),
			"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"REVIEWCTL_BIN="+binary,
			"REVIEWCTL_LAUNCHD_TEST_CALLS="+calls,
			"REVIEWCTL_LAUNCHD_TEST_STATE="+filepath.Join(temp, "launchctl-state"),
			"REVIEWCTL_LAUNCHD_TEST_BOOTOUT_FAIL=1",
			"TMPDIR="+failureTemporaryDir,
		)
		output, err := command.CombinedOutput()
		entries, readErr := os.ReadDir(failureTemporaryDir)
		if readErr != nil || len(entries) != 0 {
			t.Fatalf("temporary data remains: entries=%v err=%v", entries, readErr)
		}
		if err == nil || strings.Contains(string(output), "launchd smoke passed:") ||
			!strings.Contains(string(output), "launchd smoke could not unload temporary job") {
			t.Fatalf("bootout failure: err=%v output=%q", err, output)
		}
	})

	t.Run("temporary workspace removal failure", func(t *testing.T) {
		removalTemporaryDir := filepath.Join(temp, "removal-failure-tmp")
		if err := os.Mkdir(removalTemporaryDir, 0o700); err != nil {
			t.Fatal(err)
		}
		removalTarget := filepath.Join(temp, "removal-target")
		if err := os.WriteFile(filepath.Join(fakeBin, "rm"), []byte(`#!/bin/sh
printf '%s' "$2" >"$REVIEWCTL_LAUNCHD_TEST_RM_TARGET"
exit 71
`), 0o700); err != nil {
			t.Fatal(err)
		}
		command := exec.Command("sh", "scripts/launchd-smoke.sh")
		command.Env = append(os.Environ(),
			"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
			"REVIEWCTL_BIN="+binary,
			"REVIEWCTL_LAUNCHD_TEST_CALLS="+calls,
			"REVIEWCTL_LAUNCHD_TEST_RM_TARGET="+removalTarget,
			"REVIEWCTL_LAUNCHD_TEST_STATE="+filepath.Join(temp, "launchctl-state"),
			"TMPDIR="+removalTemporaryDir,
		)
		output, err := command.CombinedOutput()
		work, readErr := os.ReadFile(removalTarget)
		if err == nil || readErr != nil || !strings.Contains(string(output),
			"launchd smoke could not remove temporary workspace: "+string(work)) {
			t.Fatalf("workspace removal failure: err=%v output=%q work=%q readErr=%v", err, output, work, readErr)
		}
	})
}

func waitForPath(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", path)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestFullProcessReviewAndRunCycle(t *testing.T) {
	root := "."
	temp := t.TempDir()
	binary := filepath.Join(temp, "reviewctl")
	build := exec.Command("go", "build", "-o", binary, ".")
	build.Dir = root
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, output)
	}

	fakeBin := installProcessHelpers(t, temp)
	codexHome := filepath.Join(temp, "codex")

	configHome := filepath.Join(temp, "config")
	stateHome := filepath.Join(temp, "state")
	if err := os.MkdirAll(filepath.Join(configHome, "reviewctl"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := `harness: codex
model: gpt-6.1-sol
reasoning_effort: xhigh
publish: true
trusted_authors: ["dependabot[bot]"]
repositories:
  - provider: github
    repository: acme/service
`
	if err := os.WriteFile(filepath.Join(configHome, "reviewctl", "config.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(),
		"GO_WANT_REVIEWCTL_HELPER=1",
		"CODEX_HOME="+codexHome,
		"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"XDG_CONFIG_HOME="+configHome,
		"XDG_STATE_HOME="+stateHome,
		"REVIEWCTL_FAKE_STATE="+filepath.Join(temp, "published"),
		"REVIEWCTL_EXPECT_REVIEW_GRADE=default",
		"REVIEWCTL_FAKE_GIT_STATE="+filepath.Join(temp, "git-fetch"),
	)

	firstURL := "https://github.com/acme/service/pull/7"
	result := runCLI(t, env, binary, "--json", "review", firstURL)
	if result.exitCode != 0 || result.stderr != "" || result.object["status"] != "queued" {
		t.Fatalf("enqueue result: %+v", result)
	}
	result = runCLI(t, env, binary, "--json", "review", firstURL)
	if result.exitCode != 0 || result.object["status"] != "already_queued" {
		t.Fatalf("duplicate result: %+v", result)
	}
	result = runCLI(t, env, binary, "--json", "review", "not-a-url")
	if result.exitCode != 2 || result.object["status"] != "error" || result.stderr != "" {
		t.Fatalf("invalid input result: %+v", result)
	}
	if _, err := os.Stat(filepath.Join(temp, "published")); !os.IsNotExist(err) {
		t.Fatalf("review command invoked Codex: %v", err)
	}

	result = runCLI(t, env, binary, "--json", "run")
	if result.exitCode != 0 || result.stderr != "" || result.object["status"] != "success" {
		t.Fatalf("first run result: %+v", result)
	}
	if !strings.Contains(result.stdout, `"recovered":false`) {
		t.Fatalf("first run did not report publication: %+v", result)
	}
	reviewPath := filepath.Join(temp, "published.review.json")
	reviewData, err := os.ReadFile(reviewPath)
	var review submittedReview
	if err != nil || json.Unmarshal(reviewData, &review) != nil || strings.Contains(review.Body, signatureStart) {
		t.Fatalf("review with unknown model: %s %v", reviewData, err)
	}

	result = runCLI(t, env, binary, "--json", "review", firstURL)
	if result.exitCode != 0 {
		t.Fatalf("re-enqueue: %+v", result)
	}
	result = runCLI(t, env, binary, "--json", "run")
	if result.exitCode != 0 || !strings.Contains(result.stdout, `"recovered":false`) ||
		readTestCounter(filepath.Join(temp, "published.posts")) != 2 {
		t.Fatalf("same-head round result: %+v", result)
	}

	failedURL := "https://github.com/acme/service/pull/8"
	result = runCLI(t, env, binary, "--json", "review", failedURL)
	if result.exitCode != 0 {
		t.Fatalf("enqueue untrusted fixture: %+v", result)
	}
	result = runCLI(t, env, binary, "--json", "run")
	if result.exitCode != 1 || result.object["status"] != "failed" || result.stderr != "" {
		t.Fatalf("failed run result: %+v", result)
	}

	store, err := OpenStore(filepath.Join(stateHome, "reviewctl", "reviewctl.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	queue, history, _ := store.Status(context.Background(), 3)
	if len(queue) != 0 || len(history) != 3 || history[0].ErrorCode != "untrusted_author" {
		t.Fatalf("unexpected durable state: queue=%+v history=%+v", queue, history)
	}

	result = runCLI(t, env, binary, "--json", "review", firstURL)
	if result.exitCode != 0 {
		t.Fatalf("enqueue moving-head fixture: %+v", result)
	}
	if err := os.Remove(filepath.Join(temp, "published")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(reviewPath); err != nil {
		t.Fatal(err)
	}
	sessions := filepath.Join(codexHome, "sessions")
	if err := os.MkdirAll(sessions, 0o700); err != nil {
		t.Fatal(err)
	}
	log := `{"type":"session_meta","payload":{"id":"fake-root"}}
{"type":"turn_context","payload":{"model":"gpt-test","effort":"high"}}
`
	if err := os.WriteFile(filepath.Join(sessions, "fake-root.jsonl"), []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeBin, "ccusage"), []byte("#!/bin/sh\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	headChangeEnv := append(append([]string{}, env...),
		"REVIEWCTL_FAKE_HEAD_COUNTER="+filepath.Join(temp, "head-counter"))
	result = runCLI(t, headChangeEnv, binary, "--json", "run")
	if result.exitCode != 0 || result.object["status"] != "success" {
		t.Fatalf("moving head result: %+v", result)
	}
	queue, history, err = store.Status(context.Background(), 2)
	const pushed = "fedcba9876543210fedcba9876543210fedcba98"
	if err != nil || len(queue) != 0 || len(history) != 2 || history[0].Number != 7 ||
		!history[0].Success || history[0].HeadSHA != pushed || history[0].Pass != 2 ||
		history[1].RoundID != history[0].RoundID || history[1].ErrorCode != "catch_up" {
		t.Fatalf("moving head state: queue=%+v history=%+v err=%v", queue, history, err)
	}
}

func TestFullProcessDiscoveryCycles(t *testing.T) {
	temp := t.TempDir()
	binary := filepath.Join(temp, "reviewctl")
	build := exec.Command("go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, output)
	}
	fakeBin := installProcessHelpers(t, temp)
	configHome := filepath.Join(temp, "config")
	if err := os.MkdirAll(filepath.Join(configHome, "reviewctl"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := `harness: codex
publish: false
trusted_authors: ["dependabot[bot]"]
repositories:
  - provider: github
    repository: acme/service
  - provider: github
    repository: acme/other
`
	if err := os.WriteFile(filepath.Join(configHome, "reviewctl", "config.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	discoveryDir := filepath.Join(temp, "discovery")
	if err := os.Mkdir(discoveryDir, 0o700); err != nil {
		t.Fatal(err)
	}
	calls := filepath.Join(temp, "gh-list-calls")
	env := append(os.Environ(),
		"GO_WANT_REVIEWCTL_HELPER=1",
		"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"XDG_CONFIG_HOME="+configHome,
		"XDG_STATE_HOME="+filepath.Join(temp, "state"),
		"XDG_RUNTIME_DIR="+filepath.Join(temp, "runtime"),
		"REVIEWCTL_FAKE_DISCOVERY_DIR="+discoveryDir,
		"REVIEWCTL_FAKE_GH_CALLS="+calls,
	)

	writeDiscoveryFixture(t, discoveryDir, "acme/service", `[
		{"url":"https://github.com/acme/service/pull/7","number":7,"state":"OPEN","isDraft":false,"headRefOid":"a"},
		{"url":"https://github.com/acme/service/pull/8","number":8,"state":"OPEN","isDraft":true,"headRefOid":"a"}
	]`)
	writeDiscoveryFixture(t, discoveryDir, "acme/other", `[
		{"url":"https://github.com/acme/other/pull/20","number":20,"state":"OPEN","isDraft":false,"headRefOid":"a"}
	]`)
	result := runCLI(t, env, binary, "--json", "run")
	assertRunCounts(t, result, 0, map[string]float64{
		"repositories": 2, "discovery_succeeded": 2, "discovery_failed": 0, "discovered": 3,
		"enqueued": 0, "queued": 0, "attempted": 0, "succeeded": 0, "failed": 0,
	})
	callData, err := os.ReadFile(calls)
	if err != nil || string(callData) != "acme/service\nacme/other\n" {
		t.Fatalf("gh list calls = %q, err = %v", callData, err)
	}

	writeDiscoveryFixture(t, discoveryDir, "acme/service", `[
		{"url":"https://github.com/acme/service/pull/10","number":10,"state":"OPEN","isDraft":false,"headRefOid":"a"},
		{"url":"https://github.com/acme/service/pull/9","number":9,"state":"OPEN","isDraft":true,"headRefOid":"a"},
		{"url":"https://github.com/acme/service/pull/8","number":8,"state":"OPEN","isDraft":false,"headRefOid":"a"},
		{"url":"https://github.com/acme/service/pull/7","number":7,"state":"OPEN","isDraft":false,"headRefOid":"a"}
	]`)
	result = runCLI(t, env, binary, "--json", "run")
	assertRunCounts(t, result, 1, map[string]float64{
		"repositories": 2, "discovery_succeeded": 2, "discovery_failed": 0, "discovered": 5,
		"enqueued": 2, "queued": 2, "attempted": 2, "succeeded": 0, "failed": 2,
	})
	attempts := result.object["results"].([]any)
	if attempts[0].(map[string]any)["number"] != float64(8) || attempts[1].(map[string]any)["number"] != float64(10) {
		t.Fatalf("attempt order = %#v, want pull requests 8 then 10", attempts)
	}

	writeDiscoveryFixture(t, discoveryDir, "acme/service", `[
		{"url":"https://github.com/acme/service/pull/7","number":7,"state":"OPEN","isDraft":false,"headRefOid":"a"},
		{"url":"https://github.com/acme/service/pull/8","number":8,"state":"OPEN","isDraft":false,"headRefOid":"a"},
		{"url":"https://github.com/acme/service/pull/9","number":9,"state":"OPEN","isDraft":true,"headRefOid":"b"},
		{"url":"https://github.com/acme/service/pull/10","number":10,"state":"OPEN","isDraft":false,"headRefOid":"a"}
	]`)
	result = runCLI(t, env, binary, "--json", "run")
	assertRunCounts(t, result, 1, map[string]float64{
		"repositories": 2, "discovery_succeeded": 2, "discovery_failed": 0, "discovered": 5,
		"enqueued": 0, "queued": 2, "attempted": 2, "succeeded": 0, "failed": 2,
	})

	writeDiscoveryFixture(t, discoveryDir, "acme/service", `[
		{"url":"https://github.com/acme/service/pull/7","number":7,"state":"OPEN","isDraft":false,"headRefOid":"b"},
		{"url":"https://github.com/acme/service/pull/8","number":8,"state":"OPEN","isDraft":false,"headRefOid":"a"},
		{"url":"https://github.com/acme/service/pull/9","number":9,"state":"OPEN","isDraft":true,"headRefOid":"b"},
		{"url":"https://github.com/acme/service/pull/10","number":10,"state":"OPEN","isDraft":false,"headRefOid":"a"}
	]`)
	failingEnv := append(append([]string{}, env...), "REVIEWCTL_FAKE_DISCOVERY_FAIL=acme/other")
	result = runCLI(t, failingEnv, binary, "--json", "run")
	assertRunCounts(t, result, 1, map[string]float64{
		"repositories": 2, "discovery_succeeded": 1, "discovery_failed": 1, "discovered": 4,
		"enqueued": 1, "queued": 3, "attempted": 3, "succeeded": 0, "failed": 3,
	})
	discovery, ok := result.object["discovery"].([]any)
	if !ok || len(discovery) != 2 || discovery[0].(map[string]any)["repository"] != "acme/service" ||
		discovery[1].(map[string]any)["repository"] != "acme/other" ||
		discovery[1].(map[string]any)["status"] != "failed" {
		t.Fatalf("discovery outcomes = %#v", result.object["discovery"])
	}
}

func TestGitHubDiscoverySentinelPreservesBaseline(t *testing.T) {
	temp := t.TempDir()
	fakeBin := installProcessHelpers(t, temp)
	t.Setenv("GO_WANT_REVIEWCTL_HELPER", "1")
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	discoveryDir := filepath.Join(temp, "discovery")
	if err := os.Mkdir(discoveryDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("REVIEWCTL_FAKE_DISCOVERY_DIR", discoveryDir)
	repository := Repository{Provider: "github", Repository: "acme/service"}
	first := fakeDiscoveryPR{
		URL: "https://github.com/acme/service/pull/1", Number: 1, State: "OPEN", HeadRefOID: "a",
	}
	writeDiscoverySnapshots(t, discoveryDir, repository.Repository, []fakeDiscoveryPR{first})
	store := openTestStore(t)
	cfg := Config{TrustedAuthors: []string{"dependabot[bot]"}, Repositories: []Repository{repository}}
	result := discoverRepositories(context.Background(), cfg, store)
	if len(result) != 1 || result[0].Status != "success" || result[0].Observed != 1 || result[0].Enqueued != 0 {
		t.Fatalf("first discovery = %+v", result)
	}

	sentinel := make([]fakeDiscoveryPR, 1001)
	for i := range sentinel {
		number := int64(i + 1)
		sentinel[i] = fakeDiscoveryPR{
			URL: fmt.Sprintf("https://github.com/acme/service/pull/%d", number), Number: number, State: "OPEN",
			IsDraft: number != 1, HeadRefOID: "a",
		}
	}
	sentinel[0].HeadRefOID = "b"
	writeDiscoverySnapshots(t, discoveryDir, repository.Repository, sentinel)
	result = discoverRepositories(context.Background(), cfg, store)
	if len(result) != 1 || result[0].Status != "failed" || result[0].Error == nil ||
		result[0].Error.Code != "github_snapshot_too_large" {
		t.Fatalf("sentinel discovery = %+v", result)
	}
	queue, err := store.Snapshot(context.Background())
	if err != nil || len(queue) != 0 {
		t.Fatalf("sentinel changed queue: queue=%+v err=%v", queue, err)
	}

	first.HeadRefOID = "b"
	writeDiscoverySnapshots(t, discoveryDir, repository.Repository, []fakeDiscoveryPR{first})
	result = discoverRepositories(context.Background(), cfg, store)
	if len(result) != 1 || result[0].Status != "success" || result[0].Enqueued != 1 {
		t.Fatalf("sentinel advanced baseline: discovery=%+v", result)
	}
}

func assertRunCounts(t *testing.T, result cliResult, wantExit int, wants map[string]float64) {
	t.Helper()
	if result.exitCode != wantExit || result.stderr != "" {
		t.Fatalf("run result: %+v", result)
	}
	for field, want := range wants {
		if got := result.object[field]; got != want {
			t.Fatalf("%s = %#v, want %v; result=%+v", field, got, want, result)
		}
	}
}

func writeDiscoveryFixture(t *testing.T, dir, repository, body string) {
	t.Helper()
	name := strings.ReplaceAll(repository, "/", "__") + ".json"
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

type fakeDiscoveryPR struct {
	URL        string              `json:"url"`
	Number     int64               `json:"number"`
	State      string              `json:"state"`
	IsDraft    bool                `json:"isDraft"`
	HeadRefOID string              `json:"headRefOid"`
	Author     fakeDiscoveryAuthor `json:"author"`
}

type fakeDiscoveryAuthor struct {
	Login string `json:"login"`
}

func writeDiscoverySnapshots(t *testing.T, dir, repository string, snapshot []fakeDiscoveryPR) {
	t.Helper()
	data, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	writeDiscoveryFixture(t, dir, repository, string(data))
}

func TestProcessAttemptValidatesVerdictBeforePublishing(t *testing.T) {
	for _, test := range []struct {
		name        string
		login       string
		verdict     string
		wantError   string
		wantMessage string
	}{
		{name: "self-authored", login: "dependabot[bot]", verdict: "COMMENT"},
		{name: "ordinary", login: "reviewer", verdict: "COMMENT", wantError: "receipt_invalid"},
		{name: "incomplete, self-authored", login: "dependabot[bot]", verdict: "REVIEW_INCOMPLETE",
			wantError: "receipt_invalid", wantMessage: "review incomplete: Review findings"},
	} {
		t.Run(test.name, func(t *testing.T) {
			temp := t.TempDir()
			fakeBin := installProcessHelpers(t, temp)
			t.Setenv("GO_WANT_REVIEWCTL_HELPER", "1")
			t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("REVIEWCTL_FAKE_STATE", filepath.Join(temp, "published"))
			t.Setenv("REVIEWCTL_FAKE_GIT_STATE", filepath.Join(temp, "git-fetch"))
			t.Setenv("REVIEWCTL_FAKE_LOGIN", test.login)
			t.Setenv("REVIEWCTL_FAKE_VERDICT", test.verdict)

			pr, _ := ParsePullRequestURL("https://github.com/acme/service/pull/7")
			cfg := Config{
				Harness: "codex", Publish: true, TrustedAuthors: []string{"dependabot[bot]"},
				Repositories: []Repository{{Provider: "github", Repository: "acme/service"}},
			}
			store := openTestStore(t)
			result := ProcessAttempt(context.Background(), cfg, store, pr)
			if test.wantError == "" && (!result.Success || result.Verdict != "COMMENT") {
				t.Fatalf("self-authored COMMENT failed: %+v", result)
			}
			var pending int
			if err := store.db.QueryRow(`SELECT count(*) FROM review_publications`).Scan(&pending); err != nil ||
				pending != map[bool]int{true: 1, false: 0}[test.wantError == ""] {
				t.Fatalf("durable publication before Finish: pending=%d err=%v", pending, err)
			}
			if test.wantError != "" && (result.Success || result.ErrorCode != test.wantError ||
				!strings.Contains(result.ErrorMessage, test.wantMessage)) {
				t.Fatalf("unexpected review result: %+v", result)
			}
		})
	}
}

func TestProcessAttemptRejectsMissingOwnedDiscussionOutcome(t *testing.T) {
	temp := t.TempDir()
	fakeBin := installProcessHelpers(t, temp)
	t.Setenv("GO_WANT_REVIEWCTL_HELPER", "1")
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("REVIEWCTL_FAKE_STATE", filepath.Join(temp, "published"))
	t.Setenv("REVIEWCTL_FAKE_GIT_STATE", filepath.Join(temp, "git-fetch"))
	t.Setenv("REVIEWCTL_FAKE_LOGIN", "reviewer")
	t.Setenv("REVIEWCTL_FAKE_OWNED_DISCUSSION", "1")
	t.Setenv("REVIEWCTL_FAKE_OMIT_FINDING_ASSESSMENTS", "1")

	pr, _ := ParsePullRequestURL("https://github.com/acme/service/pull/7")
	cfg := Config{
		Harness: "codex", Publish: true, TrustedAuthors: []string{"dependabot[bot]"},
		Repositories: []Repository{{Provider: "github", Repository: "acme/service"}},
	}
	result := ProcessAttempt(context.Background(), cfg, openTestStore(t), pr)
	if result.Success || result.ErrorCode != "receipt_invalid" {
		t.Fatalf("missing discussion outcome result: %+v", result)
	}
}

func TestProcessAttemptAcceptsVerifiedOwnedDiscussionOutcome(t *testing.T) {
	temp := t.TempDir()
	fakeBin := installProcessHelpers(t, temp)
	t.Setenv("GO_WANT_REVIEWCTL_HELPER", "1")
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("REVIEWCTL_FAKE_STATE", filepath.Join(temp, "published"))
	t.Setenv("REVIEWCTL_FAKE_GIT_STATE", filepath.Join(temp, "git-fetch"))
	t.Setenv("REVIEWCTL_FAKE_LOGIN", "reviewer")
	t.Setenv("REVIEWCTL_FAKE_OWNED_DISCUSSION", "1")
	t.Setenv("REVIEWCTL_FAKE_DISCUSSION_ACTION", "resolved")

	pr, _ := ParsePullRequestURL("https://github.com/acme/service/pull/7")
	cfg := Config{
		Harness: "codex", Publish: true, TrustedAuthors: []string{"dependabot[bot]"},
		Repositories: []Repository{{Provider: "github", Repository: "acme/service"}},
	}
	result := ProcessAttempt(context.Background(), cfg, openTestStore(t), pr)
	if !result.Success || result.ErrorCode != "" {
		t.Fatalf("verified discussion outcome result: %+v", result)
	}
}

func TestProcessAttemptPublishesASecondRoundOnTheSameHead(t *testing.T) {
	temp := t.TempDir()
	fakeBin := installProcessHelpers(t, temp)
	t.Setenv("GO_WANT_REVIEWCTL_HELPER", "1")
	t.Setenv("PATH", fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("REVIEWCTL_FAKE_STATE", filepath.Join(temp, "published"))
	t.Setenv("REVIEWCTL_FAKE_GIT_STATE", filepath.Join(temp, "git-fetch"))
	t.Setenv("REVIEWCTL_FAKE_LOGIN", "reviewer")

	pr, _ := ParsePullRequestURL("https://github.com/acme/service/pull/7")
	cfg := Config{
		Harness: "codex", Publish: true, TrustedAuthors: []string{"dependabot[bot]"},
		Repositories: []Repository{{Provider: "github", Repository: "acme/service"}},
	}
	store := openTestStore(t)
	result := ProcessAttempt(context.Background(), cfg, store, pr)
	if !result.Success || result.Recovered {
		t.Fatalf("initial publication result: %+v", result)
	}
	if err := store.Finish(context.Background(), result); err != nil {
		t.Fatal(err)
	}
	result = ProcessAttempt(context.Background(), cfg, store, pr)
	if !result.Success || result.Recovered || result.RoundID != 2 || result.ReviewID == "123" {
		t.Fatalf("same-head round = %+v, want a separate review", result)
	}
}

func TestAgentStyleBlackBoxAcceptance(t *testing.T) {
	temp := t.TempDir()
	binary := filepath.Join(temp, "reviewctl")
	build := exec.Command("go", "build", "-o", binary, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build CLI: %v\n%s", err, output)
	}
	fakeBin := installProcessHelpers(t, temp)
	configHome := filepath.Join(temp, "config")
	if err := os.MkdirAll(filepath.Join(configHome, "reviewctl"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := `harness: codex
publish: false
trusted_authors: ["dependabot[bot]"]
repositories:
  - provider: github
    repository: acme/service
`
	if err := os.WriteFile(filepath.Join(configHome, "reviewctl", "config.yaml"), []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	discoveryDir := filepath.Join(temp, "discovery")
	if err := os.Mkdir(discoveryDir, 0o700); err != nil {
		t.Fatal(err)
	}
	writeDiscoveryFixture(t, discoveryDir, "acme/service", "[]")
	cwd := filepath.Join(temp, "caller")
	if err := os.Mkdir(cwd, 0o700); err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(),
		"GO_WANT_REVIEWCTL_HELPER=1",
		"PATH="+fakeBin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"XDG_CONFIG_HOME="+configHome,
		"XDG_STATE_HOME="+filepath.Join(temp, "state"),
		"XDG_CACHE_HOME="+filepath.Join(temp, "cache"),
		"XDG_RUNTIME_DIR="+filepath.Join(temp, "runtime"),
		"REVIEWCTL_FAKE_DISCOVERY_DIR="+discoveryDir,
	)

	help := exec.Command(binary, "--help")
	help.Dir, help.Env = cwd, env
	helpOutput, err := help.CombinedOutput()
	if err != nil || !bytes.Contains(helpOutput, []byte("init creates")) ||
		!bytes.Contains(helpOutput, []byte("doctor checks")) ||
		!bytes.Contains(helpOutput, []byte("Agent workflow: doctor -> review/bulk-review -> run -> status.")) ||
		!bytes.Contains(helpOutput, []byte("Place the global --json flag before the command.")) ||
		!bytes.Contains(helpOutput, []byte("review updates only the local queue")) ||
		!bytes.Contains(helpOutput, []byte("Only run invokes a Codex model and may publish GitHub reviews.")) {
		t.Fatalf("help err=%v output=%q", err, helpOutput)
	}

	if result := runCLIIn(t, cwd, env, binary, "--json", "init"); result.exitCode != 0 ||
		result.object["config_created"] != false || result.stderr != "" {
		t.Fatalf("init = %+v", result)
	}
	if result := runCLIIn(t, cwd, env, binary, "--json", "doctor"); result.exitCode != 0 ||
		result.object["status"] != "success" || len(result.object["prerequisites"].([]any)) != 6 || result.stderr != "" {
		t.Fatalf("doctor = %+v", result)
	}

	first := "https://github.com/acme/service/pull/7"
	second := "https://github.com/acme/service/pull/8"
	if result := runCLIIn(t, cwd, env, binary, "--json", "review", first); result.exitCode != 0 ||
		result.object["status"] != "queued" || result.stderr != "" {
		t.Fatalf("review = %+v", result)
	}
	if result := runCLIIn(t, cwd, env, binary, "--json", "review", first); result.exitCode != 0 ||
		result.object["status"] != "already_queued" {
		t.Fatalf("duplicate review = %+v", result)
	}
	bulk := runCLIIn(t, cwd, env, binary, "--json", "bulk-review", second, first)
	bulkResults := bulk.object["results"].([]any)
	if bulk.exitCode != 0 || bulk.stderr != "" || len(bulkResults) != 2 ||
		bulkResults[0].(map[string]any)["status"] != "queued" ||
		bulkResults[1].(map[string]any)["status"] != "already_queued" {
		t.Fatalf("bulk-review = %+v", bulk)
	}
	status := runCLIIn(t, cwd, env, binary, "--json", "status", "--limit", "1")
	queue := status.object["queue"].([]any)
	if status.exitCode != 0 || status.stderr != "" || len(queue) != 2 ||
		queue[0].(map[string]any)["number"] != float64(7) || queue[1].(map[string]any)["number"] != float64(8) ||
		len(status.object["history"].([]any)) != 0 || status.object["run_active"] != false {
		t.Fatalf("initial status = %+v", status)
	}
	unchangedStatus := runCLIIn(t, cwd, env, binary, "--json", "status", "--limit", "1")
	if unchangedStatus.stdout != status.stdout {
		t.Fatalf("unchanged status bytes differ:\nfirst:  %q\nsecond: %q", status.stdout, unchangedStatus.stdout)
	}

	run := runCLIIn(t, cwd, env, binary, "--json", "run")
	if run.exitCode != 1 || run.stderr != "" || run.object["status"] != "failed" ||
		run.object["discovery_succeeded"] != float64(1) || run.object["attempted"] != float64(2) ||
		len(run.object["results"].([]any)) != 2 {
		t.Fatalf("run = %+v", run)
	}
	status = runCLIIn(t, cwd, env, binary, "--json", "status", "--limit", "1")
	if len(status.object["queue"].([]any)) != 2 || len(status.object["history"].([]any)) != 1 {
		t.Fatalf("bounded retryable status = %+v", status)
	}

	invalid := runCLIIn(t, cwd, env, binary, "--json", "review", "not-a-url")
	if invalid.exitCode != 2 || invalid.stderr != "" || invalid.object["status"] != "error" {
		t.Fatalf("invalid JSON use = %+v", invalid)
	}
	human := exec.Command(binary, "review", "not-a-url")
	human.Dir, human.Env = cwd, env
	var stdout, stderr bytes.Buffer
	human.Stdout, human.Stderr = &stdout, &stderr
	if err := human.Run(); err == nil || stdout.Len() != 0 || !strings.Contains(stderr.String(), "invalid_url:") {
		t.Fatalf("human invalid use err=%v stdout=%q stderr=%q", err, stdout.String(), stderr.String())
	}
}

func installProcessHelpers(t *testing.T, temp string) string {
	t.Helper()
	fakeBin := filepath.Join(temp, "bin")
	if err := os.Mkdir(fakeBin, 0o700); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"gh", "apm", "git", "codex"} {
		script := fmt.Sprintf("#!/bin/sh\nREVIEWCTL_HELPER_NAME=%s exec %q -test.run=TestHelperProcess -- \"$@\"\n", name, self)
		if err := os.WriteFile(filepath.Join(fakeBin, name), []byte(script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return fakeBin
}

type cliResult struct {
	exitCode int
	stdout   string
	stderr   string
	object   map[string]any
}

func runCLI(t *testing.T, env []string, binary string, args ...string) cliResult {
	return runCLIIn(t, "", env, binary, args...)
}

func runCLIIn(t *testing.T, dir string, env []string, binary string, args ...string) cliResult {
	t.Helper()
	command := exec.Command(binary, args...)
	command.Dir = dir
	command.Env = env
	var stdout, stderr bytes.Buffer
	command.Stdout, command.Stderr = &stdout, &stderr
	err := command.Run()
	exitCode := 0
	if err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			t.Fatal(err)
		}
		exitCode = exitErr.ExitCode()
	}
	var object map[string]any
	decoder := json.NewDecoder(strings.NewReader(stdout.String()))
	if err := decoder.Decode(&object); err != nil {
		t.Fatalf("decode one JSON result from %q: %v", stdout.String(), err)
	}
	if decoder.Decode(&map[string]any{}) != io.EOF {
		t.Fatalf("stdout contained more than one JSON object: %q", stdout.String())
	}
	return cliResult{exitCode: exitCode, stdout: stdout.String(), stderr: stderr.String(), object: object}
}

func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_REVIEWCTL_HELPER") != "1" {
		return
	}
	separator := 0
	for i, arg := range os.Args {
		if arg == "--" {
			separator = i + 1
			break
		}
	}
	args := os.Args[separator:]
	switch os.Getenv("REVIEWCTL_HELPER_NAME") {
	case "gh":
		helperGH(args)
	case "apm":
		helperAPM(args)
	case "git":
		helperGit(args)
	case "codex":
		helperCodex(args)
	default:
		os.Exit(90)
	}
	os.Exit(0)
}

func TestRawGitHubCommandProcess(t *testing.T) {
	target := os.Getenv("REVIEWCTL_FAKE_RAW_GITHUB_TARGET")
	if target == "" {
		return
	}
	pr, _ := ParsePullRequestURL("https://github.com/acme/service/pull/7")
	var err error
	if target == "view" {
		_, err = resolveGitHub(context.Background(), pr)
	} else {
		_, err = resolveGitHubLogin(context.Background())
	}
	var coded *codedError
	if !errors.As(err, &coded) || coded.code != "github_failed" ||
		err.Error() != "gh failed: exit status 76: scripted raw GitHub failure" {
		t.Fatalf("raw GitHub error = %v", err)
	}
}

func TestCodexDescendantProcess(t *testing.T) {
	if os.Getenv("GO_WANT_REVIEWCTL_DESCENDANT") != "1" {
		return
	}
	leaderPID, _ := strconv.Atoi(os.Getenv("REVIEWCTL_FAKE_CODEX_LEADER_PID"))
	leaderExited := false
	for count := 0; ; count++ {
		if !leaderExited && leaderPID != 0 && os.Getppid() != leaderPID {
			if err := os.WriteFile(os.Getenv("REVIEWCTL_FAKE_CODEX_LEADER_EXITED"), nil, 0o600); err != nil {
				os.Exit(78)
			}
			leaderExited = true
		}
		if os.WriteFile(os.Getenv("REVIEWCTL_FAKE_DESCENDANT_SURVIVED"), []byte(strconv.Itoa(count)), 0o600) != nil {
			os.Exit(78)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func helperGit(args []string) {
	state := os.Getenv("REVIEWCTL_FAKE_GIT_STATE")
	if len(args) == 5 && args[0] == "-C" && args[2] == "fetch" && args[3] == "origin" {
		head := args[4]
		if head == "refs/pull/7/head" {
			head = fakeCatchUpHead("0123456789abcdef0123456789abcdef01234567")
		}
		if os.WriteFile(state, []byte(head), 0o600) != nil {
			os.Exit(96)
		}
		return
	}
	if len(args) == 6 && args[0] == "-C" && args[2] == "merge-base" && args[3] == "--is-ancestor" &&
		os.Getenv("REVIEWCTL_FAKE_HEADS_AFTER_CODEX") != "" {
		return
	}
	if len(args) == 5 && args[0] == "-C" && args[2] == "checkout" && args[3] == "--detach" {
		fetched, err := os.ReadFile(state)
		if err != nil || string(fetched) != args[4] {
			os.Exit(97)
		}
		if os.Remove(state) != nil {
			os.Exit(97)
		}
		return
	}
	os.Exit(98)
}

func helperGH(args []string) {
	if delay := os.Getenv("REVIEWCTL_FAKE_GITHUB_DELAY"); delay != "" {
		if target := os.Getenv("REVIEWCTL_FAKE_GITHUB_DELAY_ARGS"); target == "" || target == strings.Join(args, " ") {
			duration, err := time.ParseDuration(delay)
			if err != nil {
				os.Exit(90)
			}
			time.Sleep(duration)
		}
	}
	if helperFindingIssueGH(args) {
		return
	}
	state := os.Getenv("REVIEWCTL_FAKE_STATE")
	if len(args) >= 4 && args[0] == "api" && args[1] == "--method" && args[2] == "POST" && strings.HasSuffix(args[3], "/reviews") {
		data, err := io.ReadAll(os.Stdin)
		if err != nil {
			os.Exit(76)
		}
		var request struct {
			Commit   string          `json:"commit_id"`
			Event    string          `json:"event"`
			Body     string          `json:"body"`
			Comments []ReviewComment `json:"comments"`
		}
		if json.Unmarshal(data, &request) != nil || request.Commit == "" {
			os.Exit(76)
		}
		if os.Getenv("REVIEWCTL_FAKE_REJECT_POST") != "" ||
			(os.Getenv("REVIEWCTL_FAKE_REJECT_STALE_INLINE") != "" && request.Event == "COMMENT" && len(request.Comments) != 0) {
			fmt.Print(`{"message":"Validation Failed","errors":[{"resource":"PullRequestReview","field":"comments","code":"invalid"}],"status":"422"}`)
			fmt.Fprintln(os.Stderr, "gh: Validation Failed (HTTP 422)")
			os.Exit(1)
		}
		parts := strings.Split(args[3], "/")
		if len(parts) != 6 {
			os.Exit(76)
		}
		previous, previousErr := os.ReadFile(state + ".review.json")
		if previousErr == nil {
			var saved submittedReview
			if json.Unmarshal(previous, &saved) != nil ||
				os.WriteFile(fmt.Sprintf("%s.review-%d.json", state, saved.ID), previous, 0o600) != nil {
				os.Exit(76)
			}
		}
		id := int64(123 + readTestCounter(state+".posts"))
		review := submittedReview{ID: id, Commit: request.Commit, Body: request.Body,
			URL:   fmt.Sprintf("https://github.com/%s/%s/pull/%s#pullrequestreview-%d", parts[1], parts[2], parts[4], id),
			State: map[string]string{"APPROVE": "APPROVED", "REQUEST_CHANGES": "CHANGES_REQUESTED", "COMMENT": "COMMENTED"}[request.Event]}
		review.User.Login = os.Getenv("REVIEWCTL_FAKE_LOGIN")
		if review.User.Login == "" {
			review.User.Login = "reviewer"
		}
		encoded, _ := json.Marshal(review)
		type reviewComment struct {
			ReviewComment
			ReviewID int64 `json:"pull_request_review_id"`
		}
		var reviewComments []reviewComment
		threads := fakeGHThreads()
		for i, comment := range request.Comments {
			reviewComments = append(reviewComments, reviewComment{comment, review.ID})
			commentID := review.ID*100 + int64(i)
			threads = append(threads, githubReviewThread{
				ID: fmt.Sprintf("PRRT_inline_%d", commentID),
				Comments: []githubReviewComment{{DatabaseID: commentID, Author: review.User.Login,
					Body: comment.Body, ReviewBody: review.Body}},
			})
		}
		if len(request.Comments) != 0 {
			data, _ := json.Marshal(threads)
			if os.WriteFile(state+".threads.json", data, 0o600) != nil {
				os.Exit(76)
			}
		}
		comments, _ := json.Marshal([][]reviewComment{reviewComments})
		for name, contents := range map[string][]byte{state: []byte(strconv.FormatInt(id, 10)), state + ".review.json": encoded,
			state + ".request.json": data, state + ".comments.json": comments,
			state + ".posts": []byte(strconv.Itoa(readTestCounter(state+".posts") + 1))} {
			if os.WriteFile(name, contents, 0o600) != nil {
				os.Exit(76)
			}
		}
		if os.Getenv("REVIEWCTL_FAKE_LOST_POST_RESPONSE") != "" {
			os.Exit(76)
		}
		os.Stdout.Write(encoded)
		return
	}
	if len(args) >= 4 && args[0] == "api" && args[1] == "--method" && args[2] == "POST" && strings.HasSuffix(args[3], "/replies") {
		var request struct{ Body string }
		if json.NewDecoder(os.Stdin).Decode(&request) != nil {
			os.Exit(76)
		}
		if os.WriteFile(state+".reply-attempts", []byte(strconv.Itoa(readTestCounter(state+".reply-attempts")+1)), 0o600) != nil {
			os.Exit(76)
		}
		if os.Getenv("REVIEWCTL_FAKE_REJECT_REPLY") != "" {
			rejectFakeDiscussionReply()
		}
		threads := fakeGHThreads()
		parts := strings.Split(args[3], "/")
		if len(parts) != 8 {
			os.Exit(76)
		}
		parentID, err := strconv.ParseInt(parts[6], 10, 64)
		if err != nil {
			os.Exit(76)
		}
		target, replyID := -1, int64(1)
		for i, thread := range threads {
			if len(thread.Comments) > 0 && thread.Comments[0].DatabaseID == parentID {
				target = i
			}
			for _, comment := range thread.Comments {
				if comment.DatabaseID >= replyID {
					replyID = comment.DatabaseID + 1
				}
			}
		}
		if target < 0 {
			os.Exit(76)
		}
		threads[target].Comments = append(threads[target].Comments, githubReviewComment{
			DatabaseID: replyID, Author: "reviewer", ReplyToID: parentID, Body: request.Body})
		if os.Getenv("REVIEWCTL_FAKE_HUMAN_REPLY_AFTER_REPLY") != "" {
			author := os.Getenv("REVIEWCTL_FAKE_HUMAN_REPLY_AUTHOR")
			if author == "" {
				author = "human"
			}
			threads[target].Comments = append(threads[target].Comments, githubReviewComment{
				DatabaseID: replyID + 1, Author: author, ReplyToID: parentID, Body: "This still loses data; do not resolve it."})
		}
		payload, _ := json.Marshal(threads)
		if os.WriteFile(state+".threads.json", payload, 0o600) != nil {
			os.Exit(76)
		}
		if os.WriteFile(state+".reply-created", nil, 0o600) != nil {
			os.Exit(76)
		}
		if os.Getenv("REVIEWCTL_FAKE_REJECT_REPLY_AFTER_CREATE") != "" {
			rejectFakeDiscussionReply()
		}
		if os.Getenv("REVIEWCTL_FAKE_LOST_REPLY_RESPONSE") != "" {
			os.Exit(76)
		}
		json.NewEncoder(os.Stdout).Encode(map[string]int64{"id": replyID})
		return
	}
	if len(args) >= 2 && args[0] == "api" && strings.Contains(args[1], "/reviews/") && strings.HasSuffix(args[1], "/comments") {
		fmt.Print(`[[{"pull_request_review_id":123,"path":"main.go","position":4,"original_position":4,"body":"A finding."}]]`)
		return
	}
	if len(args) >= 2 && args[0] == "api" && strings.Contains(args[1], "/pulls/") && strings.HasSuffix(args[1], "/comments?per_page=100") {
		if response := os.Getenv("REVIEWCTL_FAKE_COMMENTS_RESPONSE"); response != "" {
			fmt.Print(response)
			return
		}
		data, err := os.ReadFile(state + ".comments.json")
		if err != nil {
			os.Exit(76)
		}
		os.Stdout.Write(data)
		return
	}
	if len(args) == 4 && args[0] == "api" && strings.Contains(args[1], "/issues/") &&
		strings.Contains(args[1], "/comments?per_page=100&since=") && args[2] == "--paginate" && args[3] == "--slurp" {
		data, err := os.ReadFile(state + ".issue-comments.json")
		if errors.Is(err, os.ErrNotExist) {
			fmt.Print("[[]]")
			return
		}
		if err != nil {
			os.Exit(76)
		}
		os.Stdout.Write(data)
		return
	}
	if len(args) == 4 && args[0] == "api" && strings.Contains(args[1], "/pulls/comments?per_page=100&since=") {
		data, err := os.ReadFile(state + ".review-inputs.json")
		if errors.Is(err, os.ErrNotExist) {
			fmt.Print("[[]]")
			return
		}
		if err != nil {
			os.Exit(76)
		}
		os.Stdout.Write(data)
		return
	}

	if len(args) >= 2 && args[0] == "api" && args[1] == "graphql" {
		threads := fakeGHThreads()
		if len(args) >= 4 && args[2] == "--input" {
			var request struct {
				Query     string
				Variables map[string]string
			}
			if json.NewDecoder(os.Stdin).Decode(&request) != nil || len(threads) == 0 {
				os.Exit(76)
			}
			target := -1
			for i := range threads {
				if threads[i].ID == request.Variables["id"] {
					target = i
				}
			}
			if target < 0 {
				os.Exit(76)
			}
			if os.Getenv("REVIEWCTL_FAKE_RESOLVE_FAILURE") != "" {
				fmt.Print(`{"errors":[{"message":"Insufficient permission to resolve the review thread"}]}`)
				return
			}
			threads[target].IsResolved = !strings.Contains(request.Query, "unresolveReviewThread")
			threads[target].ResolvedBy = ""
			if threads[target].IsResolved {
				threads[target].ResolvedBy = os.Getenv("REVIEWCTL_FAKE_LOGIN")
				if threads[target].ResolvedBy == "" {
					threads[target].ResolvedBy = "reviewer"
				}
			}
			data, _ := json.Marshal(threads)
			if os.WriteFile(state+".threads.json", data, 0o600) != nil {
				os.Exit(76)
			}
			if os.Getenv("REVIEWCTL_FAKE_LOST_RESOLVE_RESPONSE") != "" {
				os.Exit(76)
			}
			fmt.Print(`{"data":{}}`)
			return
		}
		fields := make(map[string]string)
		for _, arg := range args[2:] {
			if name, value, ok := strings.Cut(arg, "="); ok {
				fields[name] = value
			}
		}
		nodes := []any{}
		for _, thread := range threads {
			if id := fields["id"]; id != "" && thread.ID != id {
				continue
			}
			comments := []any{}
			for _, comment := range thread.Comments {
				var replyTo any
				if comment.ReplyToID != 0 {
					replyTo = map[string]int64{"databaseId": comment.ReplyToID}
				}
				comments = append(comments, map[string]any{"databaseId": comment.DatabaseID, "body": comment.Body,
					"author": map[string]string{"login": comment.Author}, "replyTo": replyTo,
					"createdAt": comment.CreatedAt, "pullRequestReview": map[string]string{"body": comment.ReviewBody}})
			}
			commentCursor := ""
			if fields["id"] != "" {
				commentCursor = fields["after"]
			}
			nodes = append(nodes, map[string]any{"id": thread.ID, "isResolved": thread.IsResolved, "resolvedBy": map[string]string{"login": thread.ResolvedBy},
				"comments": fakeGHReviewPage(comments, commentCursor)})
		}
		if fields["id"] != "" {
			if os.Getenv("REVIEWCTL_FAKE_REPLY_READBACK_FAILURE") != "" && readTestCounter(state+".reply-attempts") > 0 {
				fmt.Fprintln(os.Stderr, "gh: readback unavailable (HTTP 502)")
				os.Exit(1)
			}
			var node any
			if len(nodes) > 0 {
				node = nodes[0]
			}
			json.NewEncoder(os.Stdout).Encode(map[string]any{"data": map[string]any{"node": node}})
			return
		}
		if count := os.Getenv("REVIEWCTL_FAKE_THREAD_READS"); count != "" {
			if os.WriteFile(count, []byte(strconv.Itoa(readTestCounter(count)+1)), 0o600) != nil {
				os.Exit(76)
			}
		}
		json.NewEncoder(os.Stdout).Encode(map[string]any{
			"data": map[string]any{"repository": map[string]any{"pullRequest": map[string]any{
				"reviewThreads": fakeGHReviewPage(nodes, fields["after"]),
			}}},
		})
		return
	}
	if len(args) == 4 && args[0] == "api" && strings.HasSuffix(args[1], "/reviews") &&
		args[2] == "--paginate" && args[3] == "--slurp" {
		path := os.Getenv("REVIEWCTL_FAKE_STATE") + ".review.json"
		data, err := os.ReadFile(path)
		if os.IsNotExist(err) {
			fmt.Print("[[]]")
			return
		}
		if err != nil {
			os.Exit(76)
		}
		var reviews []json.RawMessage
		previous, err := filepath.Glob(state + ".review-*.json")
		if err != nil {
			os.Exit(76)
		}
		for _, path := range previous {
			old, err := os.ReadFile(path)
			if err != nil {
				os.Exit(76)
			}
			reviews = append(reviews, old)
		}
		reviews = append(reviews, data)
		json.NewEncoder(os.Stdout).Encode([][]json.RawMessage{reviews})
		return
	}
	for _, arg := range args {
		if strings.Contains(arg, "/reviews/") {
			path := os.Getenv("REVIEWCTL_FAKE_STATE") + ".review.json"
			data, err := os.ReadFile(path)
			if err != nil {
				os.Exit(76)
			}
			var review submittedReview
			if json.Unmarshal(data, &review) != nil {
				os.Exit(76)
			}
			rawID := filepath.Base(arg)
			if rawID != strconv.FormatInt(review.ID, 10) {
				path = state + ".review-" + rawID + ".json"
				data, err = os.ReadFile(path)
				if err != nil || json.Unmarshal(data, &review) != nil {
					os.Exit(76)
				}
			}
			if len(args) > 2 && args[1] == "--method" && args[2] == "PUT" {
				var body struct {
					Body string `json:"body"`
				}
				if json.NewDecoder(os.Stdin).Decode(&body) != nil {
					os.Exit(76)
				}
				review.Body = body.Body
				data, _ = json.Marshal(review)
				if os.WriteFile(path, data, 0o600) != nil {
					os.Exit(76)
				}
			}
			os.Stdout.Write(data)
			return
		}
	}
	rawTarget := os.Getenv("REVIEWCTL_FAKE_RAW_GITHUB_TARGET")
	rawView := rawTarget == "view" && len(args) == 5 && args[0] == "pr" && args[1] == "view" &&
		args[2] == "https://github.com/acme/service/pull/7" &&
		args[3] == "--json" && args[4] == "url,number,state,isDraft,headRefOid,author"
	rawLogin := rawTarget == "login" && len(args) == 4 && args[0] == "api" && args[1] == "user" &&
		args[2] == "--jq" && args[3] == ".login"
	if rawView || rawLogin {
		descendant := exec.Command(os.Args[0], "-test.run=TestCodexDescendantProcess")
		descendant.Env = append(os.Environ(), "GO_WANT_REVIEWCTL_DESCENDANT=1")
		descendant.Stdout, descendant.Stderr = os.Stdout, os.Stderr
		if descendant.Start() != nil || os.WriteFile(os.Getenv("REVIEWCTL_FAKE_RAW_GITHUB_READY"),
			[]byte(strconv.Itoa(descendant.Process.Pid)), 0o600) != nil {
			os.Exit(76)
		}
		fmt.Fprintln(os.Stderr, "scripted raw GitHub failure")
		os.Exit(76)
	}
	if len(args) == 2 && args[0] == "auth" && args[1] == "status" {
		appendDoctorGitHubCall("auth")
		if os.Getenv("REVIEWCTL_FAKE_DOCTOR_GITHUB_FAIL") != "" {
			fmt.Fprintln(os.Stderr, "scripted GitHub failure")
			os.Exit(76)
		}
		return
	}
	if len(args) == 5 && args[0] == "repo" && args[1] == "view" && args[3] == "--json" &&
		args[4] == "nameWithOwner" {
		appendDoctorGitHubCall("repo:" + args[2])
		fmt.Printf("{\"nameWithOwner\":%q}\n", args[2])
		return
	}
	if len(args) == 10 && args[0] == "pr" && args[1] == "list" && args[2] == "--repo" &&
		args[4] == "--state" && args[5] == "open" && args[6] == "--limit" && args[7] == "1001" &&
		args[8] == "--json" && args[9] == "url,number,state,isDraft,headRefOid,author" {
		repository := args[3]
		if ready := os.Getenv("REVIEWCTL_FAKE_DISCOVERY_READY"); ready != "" {
			if os.WriteFile(ready, nil, 0o600) != nil {
				os.Exit(89)
			}
			for {
				if _, err := os.Stat(os.Getenv("REVIEWCTL_FAKE_DISCOVERY_RELEASE")); err == nil {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
		}
		if calls := os.Getenv("REVIEWCTL_FAKE_GH_CALLS"); calls != "" {
			file, err := os.OpenFile(calls, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
			if err != nil {
				os.Exit(89)
			}
			fmt.Fprintln(file, repository)
			file.Close()
		}
		if repository == os.Getenv("REVIEWCTL_FAKE_DISCOVERY_FAIL") {
			fmt.Fprintln(os.Stderr, "scripted discovery failure")
			os.Exit(88)
		}
		dir := os.Getenv("REVIEWCTL_FAKE_DISCOVERY_DIR")
		if dir == "" {
			fmt.Println("[]")
			return
		}
		data, err := os.ReadFile(filepath.Join(dir, strings.ReplaceAll(repository, "/", "__")+".json"))
		if err != nil {
			os.Exit(87)
		}
		var snapshot []fakeDiscoveryPR
		if json.Unmarshal(data, &snapshot) != nil {
			os.Exit(87)
		}
		for i := range snapshot {
			if snapshot[i].Author.Login == "" {
				snapshot[i].Author.Login = "dependabot[bot]"
			}
		}
		json.NewEncoder(os.Stdout).Encode(snapshot)
		return
	}
	if len(args) == 4 && args[0] == "api" && args[1] == "user" && args[2] == "--jq" && args[3] == ".login" {
		login := os.Getenv("REVIEWCTL_FAKE_LOGIN")
		if login == "" {
			login = "reviewer"
		}
		fmt.Println(login)
		return
	}
	if len(args) >= 3 && args[0] == "pr" && args[1] == "view" {
		if dir := os.Getenv("REVIEWCTL_FAKE_DISCOVERY_DIR"); dir != "" {
			pr, err := ParsePullRequestURL(args[2])
			if err != nil {
				os.Exit(86)
			}
			data, err := os.ReadFile(filepath.Join(dir, strings.ReplaceAll(pr.Repository, "/", "__")+".json"))
			if err != nil {
				os.Exit(86)
			}
			var snapshot []fakeDiscoveryPR
			if json.Unmarshal(data, &snapshot) != nil {
				os.Exit(86)
			}
			for _, item := range snapshot {
				if item.Number == pr.Number {
					json.NewEncoder(os.Stdout).Encode(map[string]any{
						"url": item.URL, "number": item.Number, "state": item.State, "isDraft": item.IsDraft,
						"headRefOid": item.HeadRefOID, "author": map[string]string{"login": "dependabot[bot]"},
					})
					return
				}
			}
			os.Exit(86)
		}
		number := int64(7)
		author := "dependabot[bot]"
		head := "0123456789abcdef0123456789abcdef01234567"
		if os.Getenv("REVIEWCTL_FAKE_HEAD_AFTER_REPLY") != "" {
			if _, err := os.Stat(os.Getenv("REVIEWCTL_FAKE_STATE") + ".reply-created"); err == nil {
				head = "fedcba9876543210fedcba9876543210fedcba98"
			}
		}
		if os.Getenv("REVIEWCTL_FAKE_HEAD_AFTER_POST") != "" {
			if _, err := os.Stat(os.Getenv("REVIEWCTL_FAKE_STATE")); err == nil {
				head = "fedcba9876543210fedcba9876543210fedcba98"
			}
		}
		state := os.Getenv("REVIEWCTL_FAKE_PR_STATE")
		if state == "" {
			state = "OPEN"
		}
		if strings.HasSuffix(args[2], "/8") {
			number, author = 8, "mallory"
		}
		if counterPath := os.Getenv("REVIEWCTL_FAKE_HEAD_COUNTER"); counterPath != "" && number == 7 {
			count := 0
			if data, err := os.ReadFile(counterPath); err == nil {
				count, _ = strconv.Atoi(string(data))
			}
			if os.WriteFile(counterPath, []byte(strconv.Itoa(count+1)), 0o600) != nil {
				os.Exit(99)
			}
			if count > 0 {
				head = "fedcba9876543210fedcba9876543210fedcba98"
			}
		}
		json.NewEncoder(os.Stdout).Encode(map[string]any{
			"url": args[2], "number": number, "state": state, "isDraft": os.Getenv("REVIEWCTL_FAKE_PR_DRAFT") != "",
			"headRefOid": fakeCatchUpHead(head), "author": map[string]string{"login": author},
		})
		return
	}
	if len(args) >= 4 && args[0] == "repo" && args[1] == "clone" {
		if err := os.MkdirAll(args[3], 0o700); err != nil {
			os.Exit(91)
		}
		return
	}
	os.Exit(92)
}

func rejectFakeDiscussionReply() {
	status := os.Getenv("REVIEWCTL_FAKE_REPLY_STATUS")
	if status == "" {
		status = "422"
	}
	json.NewEncoder(os.Stdout).Encode(map[string]any{"message": "Validation Failed", "status": status,
		"errors": []map[string]string{{"resource": "PullRequestReviewComment", "field": "body", "code": "invalid"}}})
	fmt.Fprintf(os.Stderr, "gh: Validation Failed (HTTP %s)\n", status)
	os.Exit(1)
}

func fakeGHThreads() []githubReviewThread {
	var threads []githubReviewThread
	if data, err := os.ReadFile(os.Getenv("REVIEWCTL_FAKE_STATE") + ".threads.json"); err == nil {
		if json.Unmarshal(data, &threads) != nil {
			os.Exit(76)
		}
	} else if os.Getenv("REVIEWCTL_FAKE_OWNED_DISCUSSION") != "" {
		threads = append(threads, githubReviewThread{ID: "PRRT_owned",
			Comments: []githubReviewComment{{DatabaseID: 1, Author: "reviewer", Body: "Original finding.",
				ReviewBody: reviewMarker(PullRequest{Provider: "github", Repository: "acme/service", Number: 7},
					"0123456789abcdef0123456789abcdef01234567", "sha256:legacy")}}})
	}
	return threads
}

func appendDoctorCall(path, call string) {
	if path == "" {
		return
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		os.Exit(72)
	}
	fmt.Fprintln(file, call)
	if file.Close() != nil {
		os.Exit(72)
	}
}

func appendDoctorGitHubCall(call string) {
	appendDoctorCall(os.Getenv("REVIEWCTL_FAKE_DOCTOR_GITHUB_CALLS"), call)
}

func appendDoctorCodexCall(call string) {
	appendDoctorCall(os.Getenv("REVIEWCTL_FAKE_DOCTOR_CODEX_CALLS"), call)
}

func helperAPM(args []string) {
	if os.Getenv("REVIEWCTL_FAKE_DOCTOR_APM_FAIL") != "" {
		fmt.Fprintln(os.Stderr, "scripted APM failure")
		os.Exit(75)
	}
	root := ""
	for i := range args {
		if args[i] == "--root" && i+1 < len(args) {
			root = args[i+1]
			break
		}
	}
	if root == "" {
		os.Exit(94)
	}
	if !slices.Contains(args, "--frozen") {
		fmt.Fprintln(os.Stderr, "APM install requires --frozen")
		os.Exit(94)
	}
	lock, err := os.ReadFile(filepath.Join(root, "apm.lock.yaml"))
	if err != nil {
		fmt.Fprintln(os.Stderr, "read frozen APM lock:", err)
		os.Exit(94)
	}
	if !bytes.Equal(lock, embeddedAPMLock) {
		fmt.Fprintf(os.Stderr, "APM root lock SHA-256 = %x, want %x\n", sha256.Sum256(lock), sha256.Sum256(embeddedAPMLock))
		os.Exit(94)
	}
	if ready := os.Getenv("REVIEWCTL_FAKE_APM_READY"); ready != "" {
		descendant := exec.Command(os.Args[0], "-test.run=TestCodexDescendantProcess")
		descendant.Env = append(os.Environ(), "GO_WANT_REVIEWCTL_DESCENDANT=1")
		descendant.Stdout, descendant.Stderr = os.Stdout, os.Stderr
		if descendant.Start() != nil ||
			os.WriteFile(ready, []byte(root+"\n"+strconv.Itoa(descendant.Process.Pid)), 0o600) != nil {
			os.Exit(93)
		}
		os.Exit(75)
	}
	dir := filepath.Join(root, ".agents", "skills", "adversarial-code-review")
	if os.MkdirAll(dir, 0o700) != nil || os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte("review"), 0o600) != nil {
		os.Exit(93)
	}
}

func helperCodex(args []string) {
	if helperFindingIntentCodex(args) {
		return
	}
	if len(args) == 2 && args[0] == "login" && args[1] == "status" {
		appendDoctorCodexCall("login")
		if os.Getenv("REVIEWCTL_FAKE_DOCTOR_CODEX_FAIL") != "" {
			fmt.Fprintln(os.Stderr, "scripted Codex failure")
			os.Exit(74)
		}
		fmt.Println("Logged in")
		return
	}
	if want := os.Getenv("REVIEWCTL_EXPECT_REVIEW_GRADE"); want != "" {
		if !slices.Contains(args, `model_reasoning_effort="high"`) || !slices.Contains(args, "gpt-6.1-terra") ||
			!slices.Contains(args, "agents.max_threads=20") {
			fmt.Fprintln(os.Stderr, "unexpected Codex launch arguments:", args)
			os.Exit(2)
		}
		skill, err := os.ReadFile(".agents/skills/reviewctl-grade/SKILL.md")
		if err != nil || !bytes.Equal(skill, embeddedGradeSkill) ||
			!bytes.Contains(skill, []byte("Use GPT-6.1 Terra with high reasoning effort for the coordinator and all subagents.")) {
			fmt.Fprintln(os.Stderr, "bundled review grade skill must select GPT-6.1 Terra high for the coordinator and all subagents")
			os.Exit(2)
		}
	}
	jsonMode := false
	var filtered []string
	for i := 0; i < len(args); i++ {
		if args[i] == "--json" {
			jsonMode = true
			continue
		}
		if args[i] == "-c" || args[i] == "--model" {
			i++
			continue
		}
		filtered = append(filtered, args[i])
	}
	args = filtered
	if len(args) != 10 || args[0] != "exec" || args[1] != "--approve-for-me" ||
		args[2] != "--color" || args[3] != "never" || args[4] != "--cd" || args[5] == "" ||
		args[6] != "--skip-git-repo-check" || args[7] != "-o" || args[8] == "" || args[9] != "-" {
		fmt.Fprintln(os.Stderr, "Codex attempt arguments are incompatible")
		os.Exit(2)
	}
	if args[5] == os.TempDir() && args[8] == os.DevNull {
		appendDoctorCodexCall("probe")
		input, err := io.ReadAll(os.Stdin)
		if err != nil || len(input) != 0 {
			fmt.Fprintln(os.Stderr, "Codex compatibility probe requires stdin EOF")
			os.Exit(2)
		}
		switch os.Getenv("REVIEWCTL_FAKE_DOCTOR_CODEX_SIGNAL") {
		case "warnings":
			fmt.Fprintln(os.Stderr, strings.Repeat("benign warning\n", 50)+"No prompt provided via stdin.")
			os.Exit(1)
		case "incompatible":
			fmt.Fprintln(os.Stderr, "Codex attempt arguments are incompatible")
			os.Exit(2)
		case "other-exit-one":
			fmt.Fprintln(os.Stderr, "unrelated Codex failure")
			os.Exit(1)
		default:
			fmt.Fprintln(os.Stderr, "No prompt provided via stdin.")
			os.Exit(1)
		}
	}
	if ready := os.Getenv("REVIEWCTL_FAKE_CODEX_READY"); ready != "" {
		descendant := exec.Command(os.Args[0], "-test.run=TestCodexDescendantProcess")
		descendant.Env = append(os.Environ(), "GO_WANT_REVIEWCTL_DESCENDANT=1")
		if descendant.Start() != nil {
			os.Exit(77)
		}
		workspace, _ := os.Getwd()
		if os.WriteFile(ready, []byte(workspace), 0o600) != nil {
			os.Exit(77)
		}
		for {
			time.Sleep(time.Hour)
		}
	}
	if ready := os.Getenv("REVIEWCTL_FAKE_CODEX_LEAK_READY"); ready != "" {
		descendant := exec.Command(os.Args[0], "-test.run=TestCodexDescendantProcess")
		descendant.Env = append(os.Environ(), "GO_WANT_REVIEWCTL_DESCENDANT=1",
			"REVIEWCTL_FAKE_CODEX_LEADER_PID="+strconv.Itoa(os.Getpid()))
		descendant.Stdout, descendant.Stderr = os.Stdout, os.Stderr
		if descendant.Start() != nil {
			os.Exit(73)
		}
		workspace, _ := os.Getwd()
		if os.WriteFile(ready, []byte(workspace+"\n"+strconv.Itoa(os.Getpid())), 0o600) != nil {
			os.Exit(73)
		}
		return
	}
	receiptPath := ""
	for i := range args {
		if (args[i] == "-o" || args[i] == "--output-last-message") && i+1 < len(args) {
			receiptPath = args[i+1]
		}
	}
	instruction, _ := io.ReadAll(os.Stdin)
	if want := os.Getenv("REVIEWCTL_EXPECT_REVIEW_GRADE"); want != "" &&
		!strings.Contains(string(instruction), "in "+want+" grade.") {
		fmt.Fprintln(os.Stderr, "unexpected review grade in Codex instruction")
		os.Exit(2)
	}
	fields := map[string]string{}
	for _, line := range strings.Split(string(instruction), "\n") {
		if key, value, ok := strings.Cut(line, ": "); ok {
			fields[key] = value
		}
	}
	number, _ := strconv.ParseInt(fields["Pull request"], 10, 64)
	if file := os.Getenv("REVIEWCTL_FAKE_CODEX_CALLS"); file != "" {
		if os.WriteFile(file, []byte(strconv.Itoa(readTestCounter(file)+1)), 0o600) != nil {
			os.Exit(95)
		}
		if os.WriteFile(file+".instruction", instruction, 0o600) != nil {
			os.Exit(95)
		}
	}
	verdict := os.Getenv("REVIEWCTL_FAKE_VERDICT")
	if verdict == "" {
		verdict = "APPROVE"
	}
	draft := ReviewDraft{Provider: "github", Repository: fields["Repository"], Number: number,
		HeadSHA: fields["Expected head"], SkillDigest: fields["Skill digest"], Verdict: verdict,
		Body: "Review findings", Comments: []ReviewComment{}, Discussions: []DiscussionAction{}}
	var findings []map[string]any
	if snapshot := fields["Finding registry snapshot"]; snapshot != "" {
		var input FindingPass
		data, err := os.ReadFile(snapshot)
		if err != nil || json.Unmarshal(data, &input) != nil {
			os.Exit(95)
		}
		findings = helperFindingAssessments(&draft, input)
	} else if os.Getenv("REVIEWCTL_FAKE_INLINE_COMMENT") != "" {
		draft.Comments = append(draft.Comments, ReviewComment{Path: "main.go", Line: 12, Side: "RIGHT", Body: "A finding."})
	}
	if head := os.Getenv("REVIEWCTL_FAKE_RECEIPT_HEAD"); head != "" {
		draft.HeadSHA = head
	}
	data, _ := json.Marshal(draft)
	if receiptPath == "" || os.WriteFile(receiptPath, data, 0o600) != nil {
		os.Exit(95)
	}
	if path := fields["Review report path"]; path != "" {
		reportVerdict := strings.ToLower(draft.Verdict)
		if reportVerdict == "comment" {
			reportVerdict = "approve"
		}
		report, _ := json.Marshal(map[string]any{
			"schema_version": 1, "target": map[string]string{"platform": "github", "url": fields["Pull request URL"]},
			"revision": map[string]string{"base": "base", "head": draft.HeadSHA}, "result": reportVerdict, "findings": findings,
		})
		evidence := fields["Evidence directory"]
		if os.WriteFile(path, report, 0o600) != nil || os.MkdirAll(evidence, 0o700) != nil ||
			os.WriteFile(filepath.Join(evidence, "verification.txt"), []byte(draft.HeadSHA), 0o600) != nil ||
			os.WriteFile(filepath.Join(filepath.Dir(path), "axis.json"), []byte("{}"), 0o600) != nil {
			os.Exit(95)
		}
	}
	advanceFakeCatchUpHead()
	if commands := os.Getenv("REVIEWCTL_FAKE_COMMAND_AFTER_CODEX"); commands != "" {
		if os.WriteFile(os.Getenv("REVIEWCTL_FAKE_STATE")+".issue-comments.json", []byte(commands), 0o600) != nil {
			os.Exit(95)
		}
	}
	if jsonMode {
		fmt.Println(`{"type":"thread.started","thread_id":"fake-root"}`)
		fmt.Println(`{"type":"turn.completed","usage":{"input_tokens":0,"output_tokens":0}}`)
	} else {
		os.Stdout.Write(data)
	}
}

func helperFindingAssessments(draft *ReviewDraft, input FindingPass) []map[string]any {
	findings := []map[string]any{}
	draft.FindingAssessments = []FindingAssessment{}
	action := os.Getenv("REVIEWCTL_FAKE_DISCUSSION_ACTION")
	knownTitles := make(map[string]bool)
	for _, entry := range input.Registry.Findings {
		knownTitles[entry.Title] = true
		if os.Getenv("REVIEWCTL_FAKE_OMIT_FINDING_ASSESSMENTS") != "" {
			continue
		}
		assessment := FindingAssessment{KnownID: entry.ID, Reason: "Verified the updated implementation."}
		if reason := os.Getenv("REVIEWCTL_FAKE_FINDING_REASON"); reason != "" {
			assessment.Reason = reason
		}
		assessment.EvidenceKey = os.Getenv("REVIEWCTL_FAKE_EVIDENCE_KEY")
		switch {
		case action == "open_with_reply" && (entry.Status == findingFixed || entry.Status == findingRegression):
			assessment.Status = findingRegression
		case entry.Status == findingOpen || entry.Status == findingRegression:
			assessment.Status = findingOpen
			if strings.HasPrefix(action, "resolved") {
				assessment.Status = findingFixed
			}
		default:
			continue
		}
		draft.FindingAssessments = append(draft.FindingAssessments, assessment)
	}
	for _, newFinding := range []struct {
		flag, title string
		inline      bool
	}{
		{"REVIEWCTL_FAKE_INLINE_COMMENT", "A finding.", true},
		{"REVIEWCTL_FAKE_GENERAL_FINDING", "A new general finding outside the diff.", false},
	} {
		if os.Getenv(newFinding.flag) == "" || knownTitles[newFinding.title] {
			continue
		}
		id := findingID(len(findings) + 1)
		findings = append(findings, map[string]any{"id": id, "title": newFinding.title, "kind": "defect",
			"severity": "major", "confidence": "high", "axis": "correctness", "location": nil,
			"problem": newFinding.title, "proposed_solution": "Validate the input."})
		assessment := FindingAssessment{ReportID: id, Status: findingOpen, Reason: newFinding.title}
		if newFinding.inline {
			draft.Comments = append(draft.Comments, ReviewComment{Path: "main.go", Line: 12, Side: "RIGHT", Body: newFinding.title})
			assessment.Comment = len(draft.Comments)
		}
		draft.FindingAssessments = append(draft.FindingAssessments, assessment)
	}
	return findings
}
