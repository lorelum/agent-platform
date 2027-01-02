package sandboxdaemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	daemonv1 "github.com/lorelum/agent-platform/contracts/sandbox/daemon/v1"
)

// ExecConfig holds immutable instance-scoped exec settings.
type ExecConfig struct {
	TemplateEnv       map[string]string
	BaseHome          string
	BaseTmpDir        string
	LogTotalMaxBytes  int64
	LogStreamMaxBytes int64
	ReapTimeout       time.Duration
}

func (c ExecConfig) withDefaults() ExecConfig {
	if c.BaseHome == "" {
		c.BaseHome = daemonv1.DefaultBaseHome
	}
	if c.BaseTmpDir == "" {
		c.BaseTmpDir = daemonv1.DefaultBaseTmpDir
	}
	if c.LogTotalMaxBytes <= 0 {
		c.LogTotalMaxBytes = daemonv1.LogTotalRetainedMaxBytes
	}
	if c.LogStreamMaxBytes <= 0 {
		c.LogStreamMaxBytes = daemonv1.LogStreamRetainedMaxBytes
	}
	if c.ReapTimeout <= 0 {
		c.ReapTimeout = time.Duration(daemonv1.ExecReapTimeoutSeconds) * time.Second
	}
	if c.TemplateEnv != nil {
		cp := make(map[string]string, len(c.TemplateEnv))
		for k, v := range c.TemplateEnv {
			cp[k] = v
		}
		c.TemplateEnv = cp
	}
	return c
}

type execRunner struct {
	state         *StateMachine
	layout        Layout
	cfg           ExecConfig
	totalLogBytes atomic.Int64
}

func newExecRunner(state *StateMachine, layout Layout, cfg ExecConfig) *execRunner {
	return &execRunner{
		state:  state,
		layout: layout,
		cfg:    cfg.withDefaults(),
	}
}

func (r *execRunner) resolveWorkCwd(wireCwd string) (string, *daemonOpError) {
	rel := strings.TrimPrefix(wireCwd, daemonv1.MountWorkRoot)
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" {
		rel = "."
	}
	workRoot, err := os.OpenRoot(r.layout.WorkRoot)
	if err != nil {
		return "", opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "work root unavailable")
	}
	defer workRoot.Close()

	info, err := workRoot.Stat(rel)
	if err != nil {
		if os.IsNotExist(err) {
			return "", opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeExecCwdMissing, "working directory does not exist")
		}
		return "", opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeExecCwdMissing, "working directory is not accessible within /work")
	}
	if !info.IsDir() {
		return "", opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeExecCwdMissing, "working directory is not a directory")
	}
	if rel == "." {
		return r.layout.WorkRoot, nil
	}
	// Resolve symlinks strictly inside workRoot and ensure real path stays under WorkRoot.
	realRoot, err := filepath.EvalSymlinks(r.layout.WorkRoot)
	if err != nil {
		return "", opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "work root unavailable")
	}
	candidate := filepath.Join(r.layout.WorkRoot, filepath.FromSlash(rel))
	realCwd, err := filepath.EvalSymlinks(candidate)
	if err != nil {
		return "", opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeExecCwdMissing, "working directory cannot be resolved")
	}
	relReal, err := filepath.Rel(realRoot, realCwd)
	if err != nil || relReal == ".." || strings.HasPrefix(relReal, ".."+string(os.PathSeparator)) ||
		relReal == ".staging" || strings.HasPrefix(relReal, ".staging"+string(os.PathSeparator)) {
		return "", opErr(http.StatusUnprocessableEntity, daemonv1.ErrCodeExecCwdMissing, "working directory is outside the allowed workspace")
	}
	return realCwd, nil
}

// ExecGatewayCredentials carries transient per-exec gateway credentials delivered
// over mTLS headers for a single injectGateway=true child process. Never persisted
// in StateMachine, ExecState, logs, or daemon process environment.
type ExecGatewayCredentials struct {
	URL   string
	Token string
}

func (r *execRunner) defaultPath() string {
	if r.layout.WorkRoot == "" || r.layout.WorkRoot == daemonv1.MountWorkRoot {
		return daemonv1.DefaultBasePath
	}
	return daemonv1.DefaultSystemPath + ":" + filepath.Join(r.layout.WorkRoot, "bin") + ":" + filepath.Join(r.layout.WorkRoot, "tools", "bin")
}

func (r *execRunner) buildWhitelistedEnv(reqEnv map[string]string, gwCreds *ExecGatewayCredentials) ([]string, string) {
	merged := map[string]string{
		"PATH":   r.defaultPath(),
		"HOME":   r.cfg.BaseHome,
		"TMPDIR": r.cfg.BaseTmpDir,
		"LANG":   daemonv1.DefaultBaseLang,
	}
	for k, v := range r.cfg.TemplateEnv {
		if !daemonv1.IsReservedEnvKey(k) {
			merged[k] = v
		}
	}
	for k, v := range reqEnv {
		if !daemonv1.IsReservedEnvKey(k) {
			merged[k] = v
		}
	}
	// Platform-pinned HOME and TMPDIR are never overridable.
	merged["HOME"] = r.cfg.BaseHome
	merged["TMPDIR"] = r.cfg.BaseTmpDir
	// Inject gateway credentials ONLY for explicitly authorized injectGateway=true execs.
	if gwCreds != nil {
		merged[daemonv1.EnvChildGatewayURL] = gwCreds.URL
		merged[daemonv1.EnvChildGatewayToken] = gwCreds.Token
	}

	keys := slices.Sorted(maps.Keys(merged))
	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+merged[k])
	}
	return out, merged["PATH"]
}

// resolveExecutable looks up argv[0] strictly against the final merged PATH and cwd,
// never implicitly reading the daemon's own PATH and never invoking a shell.
func resolveExecutable(file, envPath, cwd string) (string, error) {
	if file == "" {
		return "", errors.New("empty executable")
	}
	if strings.ContainsRune(file, '/') {
		candidate := file
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(cwd, candidate)
		}
		if err := checkExecutableFile(candidate); err != nil {
			return "", err
		}
		return candidate, nil
	}
	for _, dir := range filepath.SplitList(envPath) {
		if dir == "" {
			dir = cwd
		} else if !filepath.IsAbs(dir) {
			dir = filepath.Join(cwd, dir)
		}
		candidate := filepath.Join(dir, file)
		if err := checkExecutableFile(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", fmt.Errorf("executable %q not found in PATH", file)
}

func checkExecutableFile(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return errors.New("executable path is a directory")
	}
	if info.Mode()&0o111 == 0 {
		return errors.New("file is not executable")
	}
	return nil
}

func (r *execRunner) createExecLogFiles(execID string) (stdoutFile, stderrFile *os.File, err error) {
	stateRoot, err := os.OpenRoot(r.layout.StateDir)
	if err != nil {
		return nil, nil, err
	}
	defer stateRoot.Close()

	if mkErr := stateRoot.Mkdir("execs", 0o750); mkErr != nil && !os.IsExist(mkErr) {
		return nil, nil, mkErr
	}
	execRelDir := filepath.Join("execs", execID)
	if mkErr := stateRoot.Mkdir(execRelDir, 0o750); mkErr != nil && !os.IsExist(mkErr) {
		return nil, nil, mkErr
	}
	stdoutFile, err = stateRoot.OpenFile(filepath.Join(execRelDir, "stdout.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		return nil, nil, err
	}
	stderrFile, err = stateRoot.OpenFile(filepath.Join(execRelDir, "stderr.log"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o640)
	if err != nil {
		_ = stdoutFile.Close()
		return nil, nil, err
	}
	return stdoutFile, stderrFile, nil
}

// StartAndRun executes the lock-free preparation, spawn linearization, execve,
// and background runner launch for an admitted ExecSession.
func (r *execRunner) StartAndRun(session *ExecSession, req daemonv1.ExecRequest, stdinBytes []byte, gwCreds *ExecGatewayCredentials) (daemonv1.ExecState, *daemonOpError) {
	realCwd, cwdErr := r.resolveWorkCwd(req.Cwd)
	if cwdErr != nil {
		session.FailNotStarted(cwdErr.code)
		return daemonv1.ExecState{}, cwdErr
	}

	envSlice, finalPath := r.buildWhitelistedEnv(req.Env, gwCreds)
	resolvedBin, lookErr := resolveExecutable(req.Argv[0], finalPath, realCwd)

	stdoutFile, stderrFile, logErr := r.createExecLogFiles(req.ExecID)
	if logErr != nil {
		state := session.FailSpawn()
		return state, nil
	}

	stdinR, stdinW, err := os.Pipe()
	if err != nil {
		_ = stdoutFile.Close()
		_ = stderrFile.Close()
		return session.FailSpawn(), nil
	}
	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutFile.Close()
		_ = stderrFile.Close()
		return session.FailSpawn(), nil
	}
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stdoutFile.Close()
		_ = stderrFile.Close()
		return session.FailSpawn(), nil
	}

	closeAllPipes := func() {
		_ = stdinR.Close()
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stdoutW.Close()
		_ = stderrR.Close()
		_ = stderrW.Close()
		_ = stdoutFile.Close()
		_ = stderrFile.Close()
	}

	proceed, abortedState := session.LinearizeSpawn()
	if !proceed {
		closeAllPipes()
		return abortedState, nil
	}

	var (
		cmd      *exec.Cmd
		startErr error
	)
	if lookErr != nil {
		startErr = lookErr
	} else {
		cmd = &exec.Cmd{
			Path:   resolvedBin,
			Args:   append([]string(nil), req.Argv...),
			Dir:    realCwd,
			Env:    envSlice,
			Stdin:  stdinR,
			Stdout: stdoutW,
			Stderr: stderrW,
		}
		startErr = startExecProcess(cmd)
	}

	// Close child-side pipe ends in parent immediately regardless of start outcome.
	_ = stdinR.Close()
	_ = stdoutW.Close()
	_ = stderrW.Close()

	if startErr != nil {
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stderrR.Close()
		_ = stdoutFile.Close()
		_ = stderrFile.Close()
		return session.FailSpawn(), nil
	}

	pgid := cmd.Process.Pid
	ackState, immediateCancel := session.CompleteSpawn(pgid)

	// Hand sole ownership of cmd.Wait, signals, pipes, and reaping to one runner goroutine.
	go r.runProcess(session, cmd, pgid, stdinBytes, stdinW, stdoutR, stderrR, stdoutFile, stderrFile, immediateCancel)

	return ackState, nil
}

func (r *execRunner) runProcess(
	session *ExecSession,
	cmd *exec.Cmd,
	pgid int,
	stdinBytes []byte,
	stdinW, stdoutR, stderrR, stdoutFile, stderrFile *os.File,
	immediateCancel *execCancelIntent,
) {
	// 1. Async stdin pump: writes all stdinBytes then closes stdinW; tolerates EPIPE.
	var stdinCloseOnce sync.Once
	closeStdin := func() {
		stdinCloseOnce.Do(func() { _ = stdinW.Close() })
	}
	go func() {
		defer closeStdin()
		if len(stdinBytes) > 0 {
			_, _ = stdinW.Write(stdinBytes)
		}
	}()

	// 2. Async stdout & stderr drain pumps (bounded by per-stream 16 MiB & global 192 MiB).
	stdoutDone := make(chan struct{})
	go func() {
		defer close(stdoutDone)
		defer stdoutR.Close()
		defer stdoutFile.Close()
		r.pumpLogStream(stdoutR, stdoutFile, session.rec.stdout)
	}()
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		defer stderrR.Close()
		defer stderrFile.Close()
		r.pumpLogStream(stderrR, stderrFile, session.rec.stderr)
	}()

	// 3. Sole owner of cmd.Wait() for leaderPid (never raced by wildcard Wait4(-1)).
	waitDone := make(chan error, 1)
	go func() {
		waitDone <- cmd.Wait()
	}()

	// 4. Command effectiveDeadline timer (arbitrated atomically via StateMachine).
	rem := session.EffectiveDeadline.Sub(r.state.Now())
	if rem < 0 {
		rem = 0
	}
	deadlineTimer := time.NewTimer(rem)
	defer deadlineTimer.Stop()
	deadlineCh := deadlineTimer.C

	var (
		waitErr    error
		leaderDone bool
		cancelReq  *execCancelIntent
	)

	if immediateCancel != nil {
		cancelReq = immediateCancel
	} else {
		var reapTick <-chan time.Time
		if os.Getpid() == 1 {
			ticker := time.NewTicker(250 * time.Millisecond)
			defer ticker.Stop()
			reapTick = ticker.C
		}
		for !leaderDone && cancelReq == nil {
			select {
			case waitErr = <-waitDone:
				leaderDone = true
			case <-reapTick:
				reapExitedChildren(pgid)
			case intent := <-session.rec.cancelCh:
				cp := intent
				cancelReq = &cp
			case <-deadlineCh:
				deadlineCh = nil
				termBy := daemonv1.TerminatedByExecTimeout
				if !r.state.Now().Before(session.SandboxDeadline) || session.EffectiveDeadline.Equal(session.SandboxDeadline) {
					termBy = daemonv1.TerminatedBySandboxDeadline
				}
				r.state.withLock(func(_ time.Time) context.CancelFunc {
					r.state.requestExecCancelLocked(session.rec, execCancelIntent{
						terminatedBy: termBy,
						timedOut:     true,
						grace:        time.Duration(daemonv1.DefaultGraceSeconds) * time.Second,
					})
					return nil
				})
			}
		}
	}

	// Stop feeding stdin once leader exited or termination begins.
	closeStdin()

	reapClean := true
	reapDeadline := time.Now().Add(r.cfg.ReapTimeout)

	if cancelReq != nil && !leaderDone {
		if cancelReq.grace > 0 {
			_ = signalProcessGroup(pgid, true) // SIGTERM
			graceTimer := time.NewTimer(cancelReq.grace)
			select {
			case waitErr = <-waitDone:
				leaderDone = true
			case <-graceTimer.C:
			}
			graceTimer.Stop()
		}
		if !leaderDone {
			_ = signalProcessGroup(pgid, false) // SIGKILL
			reapDeadline = time.Now().Add(r.cfg.ReapTimeout)
			reapTimer := time.NewTimer(time.Until(reapDeadline))
			select {
			case waitErr = <-waitDone:
				leaderDone = true
			case <-reapTimer.C:
				reapClean = false
			}
			reapTimer.Stop()
		} else {
			reapDeadline = time.Now().Add(r.cfg.ReapTimeout)
		}
	}

	// Reap remaining process group members and (when PID 1) adopted detached orphans.
	if leaderDone {
		if !reapProcessTree(pgid, reapDeadline) {
			reapClean = false
		}
	}

	// Wait bounded by remaining reapDeadline for stdout/stderr pumps to finish draining.
	if !waitPumps(stdoutDone, stderrDone, reapDeadline) {
		reapClean = false
		// Force-close read ends to unblock stuck pumps (e.g. non-PID-1 detached holder).
		_ = stdoutR.Close()
		_ = stderrR.Close()
		waitPumps(stdoutDone, stderrDone, time.Now().Add(250*time.Millisecond))
	}

	var (
		exitCode *int
		sigNum   *int
	)
	if leaderDone {
		exitCode, sigNum = extractWaitOutcome(cmd, waitErr)
	}

	var (
		status       string
		timedOut     bool
		terminatedBy string
		errCode      string
	)
	if cancelReq != nil {
		if cancelReq.timedOut {
			status = daemonv1.ExecStatusTimedOut
			timedOut = true
		} else {
			status = daemonv1.ExecStatusCancelled
		}
		terminatedBy = cancelReq.terminatedBy
	} else if !reapClean {
		// Cleanup failure must NEVER be reported as succeeded.
		status = daemonv1.ExecStatusFailed
	} else if exitCode != nil && *exitCode == 0 {
		status = daemonv1.ExecStatusSucceeded
	} else {
		status = daemonv1.ExecStatusFailed
	}
	if !reapClean {
		errCode = daemonv1.ErrCodeReapFailed
	}

	session.Finish(ExecOutcome{
		Status:       status,
		ExitCode:     exitCode,
		Signal:       sigNum,
		TimedOut:     timedOut,
		TerminatedBy: terminatedBy,
		ReapClean:    reapClean,
		ErrorCode:    errCode,
	})
}

func waitPumps(a, b <-chan struct{}, deadline time.Time) bool {
	waitOne := func(ch <-chan struct{}) bool {
		rem := time.Until(deadline)
		if rem <= 0 {
			select {
			case <-ch:
				return true
			default:
				return false
			}
		}
		timer := time.NewTimer(rem)
		defer timer.Stop()
		select {
		case <-ch:
			return true
		case <-timer.C:
			return false
		}
	}
	okA := waitOne(a)
	okB := waitOne(b)
	return okA && okB
}

func (r *execRunner) pumpLogStream(src *os.File, dst *os.File, stream *execLogStream) {
	buf := make([]byte, 32*1024)
	var written int64
	writing := true

	for {
		n, err := src.Read(buf)
		if n > 0 {
			// Advance emittedBytes BEFORE retainedBytes so concurrent readers loading
			// retainedBytes then emittedBytes never observe emitted < retained.
			stream.emittedBytes.Add(int64(n))
			chunk := buf[:n]
			var wn int
			if writing {
				streamRem := r.cfg.LogStreamMaxBytes - written
				if streamRem > 0 {
					want := int64(n)
					if want > streamRem {
						want = streamRem
					}
					reserved := reserveGlobalLogBudget(&r.totalLogBytes, r.cfg.LogTotalMaxBytes, want)
					if reserved > 0 {
						var wErr error
						wn, wErr = dst.Write(chunk[:reserved])
						if int64(wn) < reserved {
							r.totalLogBytes.Add(-(reserved - int64(wn)))
						}
						if wn > 0 {
							written += int64(wn)
							// Publish retainedBytes strictly AFTER dst.Write commits so
							// concurrent slice readers never observe unwritten bytes.
							stream.retainedBytes.Store(written)
						}
						if wErr != nil {
							writing = false
						}
					}
				}
			}
			// Exactly hitting the cap with no further bytes leaves truncated=false;
			// dropping even 1 byte (whether same chunk or a subsequent chunk) flips truncated=true.
			if int64(wn) < int64(n) {
				stream.truncated.Store(true)
				writing = false
			}
		}
		if err != nil {
			return
		}
	}
}

func reserveGlobalLogBudget(used *atomic.Int64, maxBytes, want int64) int64 {
	for {
		cur := used.Load()
		avail := maxBytes - cur
		if avail <= 0 {
			return 0
		}
		take := want
		if take > avail {
			take = avail
		}
		if used.CompareAndSwap(cur, cur+take) {
			return take
		}
	}
}

type logSliceResult struct {
	Stream       string
	Offset       int64
	NextOffset   int64
	TotalBytes   int64
	EmittedBytes int64
	Truncated    bool
	EOF          bool
	SliceSHA256  string
	Data         []byte
}

func (r *execRunner) readLogSlice(execID, streamName string, offset, maxBytes int64) (logSliceResult, *daemonOpError) {
	stream, terminal, errResp, code := r.state.GetExecLogHandle(execID, streamName)
	if errResp != nil {
		return logSliceResult{}, opErr(code, errResp.Code, errResp.Message)
	}
	emitted, totalRetained, truncated := stream.snapshot()

	if offset > totalRetained {
		return logSliceResult{}, opErr(http.StatusRequestedRangeNotSatisfiable, daemonv1.ErrCodeLogOffsetOutOfRange, "log offset exceeds total retained bytes")
	}

	toRead := totalRetained - offset
	if toRead > maxBytes {
		toRead = maxBytes
	}

	var data []byte
	if toRead > 0 {
		stateRoot, err := os.OpenRoot(r.layout.StateDir)
		if err != nil {
			return logSliceResult{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "daemon state directory unavailable")
		}
		defer stateRoot.Close()

		relPath := filepath.Join("execs", execID, streamName+".log")
		// Refuse symlinks or special files (FIFO/device) before and after open.
		linfo, err := stateRoot.Lstat(relPath)
		if err != nil || !linfo.Mode().IsRegular() {
			return logSliceResult{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "log file unavailable or tampered")
		}
		f, err := openLogFileNoBlock(stateRoot, relPath)
		if err != nil {
			return logSliceResult{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to open log file")
		}
		defer f.Close()

		finfo, err := f.Stat()
		if err != nil || !finfo.Mode().IsRegular() {
			return logSliceResult{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "log file is not a regular file")
		}
		buf := make([]byte, toRead)
		n, readErr := f.ReadAt(buf, offset)
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return logSliceResult{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "failed to read log slice")
		}
		if int64(n) < toRead {
			// Same-UID workload truncated or modified the backing log file beneath us;
			// do not lie about EOF or zero-pad missing bytes.
			return logSliceResult{}, opErr(http.StatusInternalServerError, daemonv1.ErrCodeLayoutNotReady, "log file shorter than retained byte count")
		}
		data = buf[:n]
	}

	nextOffset := offset + int64(len(data))
	sum := sha256.Sum256(data)
	return logSliceResult{
		Stream:       streamName,
		Offset:       offset,
		NextOffset:   nextOffset,
		TotalBytes:   totalRetained,
		EmittedBytes: emitted,
		Truncated:    truncated,
		EOF:          terminal && nextOffset == totalRetained,
		SliceSHA256:  hex.EncodeToString(sum[:]),
		Data:         data,
	}, nil
}
