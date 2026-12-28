package builder

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	// ErrTimeout means the container ran past its time limit and was removed.
	ErrTimeout = errors.New("the container ran past its time limit")
	// ErrOutputLimit means the container wrote more than it may; it was removed.
	ErrOutputLimit = errors.New("the container wrote more than its output limit")
	// ErrContainer means podman itself could not run the container (no image, no permission, a bad option).
	ErrContainer = errors.New("podman could not run the container")
	// ErrLeftover means a container could not be shown to be gone after its run.
	ErrLeftover = errors.New("a container is still there after its run")
)

// Mount is a file or folder of the builder shown to the container, read only unless Writable is set.
type Mount struct {
	Source   string
	Target   string
	Writable bool
}

// ContainerLimits caps one container.
type ContainerLimits struct {
	// Timeout is the wall-clock time; the builder kills the container at it, and podman's own timer is set a little
	// later as a second line.
	Timeout   time.Duration
	MemoryMiB int
	CPUs      float64
	Pids      int
	// WorkMiB is the size of the tmpfs at /work, the only place the container may write.
	WorkMiB int
	// MaxStdout and MaxStderr cap what the builder takes of the container's output.
	MaxStdout int64
	MaxStderr int64
}

// Spec is one container run: the image, the command, what it may see and what it may use up.
type Spec struct {
	// Name is the container's name; the builder picks it, so it can find and remove the container by it.
	Name    string
	Image   string
	Command []string
	Env     map[string]string
	Mounts  []Mount
	Limits  ContainerLimits
	// User is the numeric user and group inside the container ("1000:1000").
	User string
	// WorkExec lets the container run programs from /work. Only the build stage sets it: the bundlers' native modules
	// and esbuild's binary sit in the plugin's own node_modules, which that stage unpacks into /work, and a kernel does
	// not map a file of a noexec mount as code. Every other stage keeps /work noexec.
	WorkExec bool
	// Owner marks the container as the builder's own (a label): the identity of the work folder that made it. A run of
	// the same builder after a crash finds its containers by it, and no container of another builder or of anything
	// else is ever touched.
	Owner string
	// Stdout is the result stream, Stderr the log; the runner caps both at the limits.
	Stdout io.Writer
	Stderr io.Writer
}

// Runner runs one container to its end and returns its exit code. An error is a failure of the run itself (a time
// limit, an output limit, podman): the exit code of a container that ran is not an error.
type Runner interface {
	Run(ctx context.Context, spec Spec) (int, error)
}

// OwnerLabel is the label that tells whose container it is.
const OwnerLabel = "mndw.builder"

// ContainerArgs is the one place that builds the arguments of `podman run`, so every container of every stage has
// every limit. The container has no network at all (an egress socket is a mount, not a network), a read-only root,
// one size-capped tmpfs, no capability, no new privileges, and it is removed when it ends. The image is never pulled.
func ContainerArgs(spec Spec) []string {
	limits := spec.Limits
	memory := strconv.Itoa(limits.MemoryMiB) + "m"
	work := "rw,noexec,nosuid,nodev"

	if spec.WorkExec {
		work = "rw,nosuid,nodev"
	}

	args := []string{
		"run",
		"--rm",
		"--pull=never",
		"--name=" + spec.Name,
		"--network=none",
		"--cap-drop=all",
		"--security-opt=no-new-privileges",
		"--read-only",
		"--read-only-tmpfs=false",
		"--log-driver=none",
		"--memory=" + memory,
		"--memory-swap=" + memory,
		"--cpus=" + strconv.FormatFloat(limits.CPUs, 'f', -1, 64),
		"--pids-limit=" + strconv.Itoa(limits.Pids),
		"--ulimit=core=0",
		"--timeout=" + strconv.Itoa(int(limits.Timeout.Seconds())+15),
		"--user=" + spec.User,
		"--workdir=/work",
		"--tmpfs=/work:" + work + ",mode=1777,size=" + strconv.Itoa(limits.WorkMiB) + "m",
		// Some tools (pnpm 12) keep lock files in /tmp whatever TMPDIR says; a small tmpfs of its own is all they get.
		"--tmpfs=/tmp:rw,noexec,nosuid,nodev,mode=1777,size=16m",
		// The host's /etc/hosts holds the server's own names and addresses: the container gets an empty one.
		"--no-hosts",
	}

	if spec.Owner != "" {
		args = append(args, "--label="+OwnerLabel+"="+spec.Owner)
	}

	names := make([]string, 0, len(spec.Env))

	for name := range spec.Env {
		names = append(names, name)
	}

	sort.Strings(names)

	for _, name := range names {
		args = append(args, "--env="+name+"="+spec.Env[name])
	}

	for _, m := range spec.Mounts {
		mount := "--mount=type=bind,source=" + m.Source + ",destination=" + m.Target

		if !m.Writable {
			mount += ",readonly"
		}

		args = append(args, mount)
	}

	// The command is the entrypoint and its arguments, after the image: the image's own entrypoint never runs.
	args = append(args, "--entrypoint="+spec.Command[0], spec.Image)

	return append(args, spec.Command[1:]...)
}

// PodmanRunner runs containers with rootless podman. It starts `podman run` and nothing else of podman's, apart from
// removing what it started: the build and check stages that come later use the same run.
type PodmanRunner struct {
	// Binary is the podman program; empty means "podman" from PATH.
	Binary string
	// CallTimeout is the time limit of each short call besides the run (remove, exists); zero means 30 seconds.
	CallTimeout time.Duration
	// Dir is the folder `podman run` starts in. When the kernel kills a container for memory, conmon leaves an empty
	// file called "oom" in the folder it was started from, so this is a folder that is the builder's own, not wherever
	// the builder happened to start. Empty means the folder of the builder.
	Dir string
}

func (p *PodmanRunner) binary() string {
	if p.Binary != "" {
		return p.Binary
	}

	return "podman"
}

// environment keeps what rootless podman needs and nothing else of the builder's environment.
func environment() []string {
	var env []string

	for _, name := range []string{"PATH", "HOME", "XDG_RUNTIME_DIR", "DBUS_SESSION_BUS_ADDRESS", "USER", "LOGNAME"} {
		if value, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+value)
		}
	}

	return env
}

// guard counts what a container writes and cuts it off at the limit, and tells the runner to kill the container.
type guard struct {
	mu   sync.Mutex
	dst  io.Writer
	left int64
	// lossy keeps the container running when it writes more than the limit and drops the excess: for a log, which
	// the service caps anyway. Without it the container is killed (a result stream that is too long is no result).
	lossy    bool
	over     bool
	failed   bool
	onBreach func()
}

func (g *guard) Write(b []byte) (int, error) {
	g.mu.Lock()

	defer g.mu.Unlock()

	if g.over || g.failed {
		return 0, io.ErrClosedPipe
	}

	if int64(len(b)) > g.left {
		if g.lossy {
			g.left = 0

			return len(b), nil
		}

		g.over = true

		g.onBreach()

		return 0, ErrOutputLimit
	}

	g.left -= int64(len(b))

	if g.dst == nil {
		return len(b), nil
	}

	n, err := g.dst.Write(b)
	if err != nil {
		g.failed = true

		g.onBreach()
	}

	return n, err
}

// Run starts the container, waits for it, and on a time limit, a cancel or an output limit kills and removes it and
// checks that it is gone.
func (p *PodmanRunner) Run(ctx context.Context, spec Spec) (int, error) {
	if len(spec.Command) == 0 || spec.Name == "" || spec.Image == "" {
		return 0, errors.New("builder: a container needs a name, an image and a command")
	}

	cmd := exec.Command(p.binary(), ContainerArgs(spec)...)

	cmd.Dir = p.Dir
	cmd.Env = environment()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}

	var stderrTail bytes.Buffer

	if spec.Stderr == nil {
		spec.Stderr = io.Discard
	}

	breach := make(chan struct{}, 1)
	signalBreach := func() {
		select {
		case breach <- struct{}{}:
		default:
		}
	}

	stdout := &guard{dst: spec.Stdout, left: spec.Limits.MaxStdout, onBreach: signalBreach}
	stderr := &guard{
		dst:      io.MultiWriter(spec.Stderr, &tail{buf: &stderrTail, max: 2048}),
		left:     spec.Limits.MaxStderr,
		lossy:    true,
		onBreach: signalBreach,
	}

	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if err := cmd.Start(); err != nil {
		return 0, fmt.Errorf("%w: start: %w", ErrContainer, err)
	}

	finished := make(chan error, 1)

	go func() { finished <- cmd.Wait() }()

	timer := time.NewTimer(spec.Limits.Timeout)

	defer timer.Stop()

	var cause error

	select {
	case err := <-finished:
		return p.finish(ctx, spec, err, stdout, stderr, &stderrTail)
	case <-timer.C:
		cause = ErrTimeout
	case <-breach:
		cause = ErrOutputLimit
	case <-ctx.Done():
		cause = ctx.Err()
	}

	// The kill is mine: the container, then the `podman run` that waits for it.
	removeErr := p.remove(spec.Name)

	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)

	select {
	case waitErr := <-finished:
		// The end of the killed process says nothing new: the cause is already known.
		_ = waitErr
	case <-time.After(10 * time.Second):
		removeErr = errors.Join(removeErr, errors.New("podman run did not end"))
	}

	if err := p.gone(spec.Name); err != nil {
		return 0, errors.Join(cause, err, removeErr)
	}

	return 0, cause
}

func (p *PodmanRunner) finish(ctx context.Context, spec Spec, waitErr error, stdout, stderr *guard, tailBuf *bytes.Buffer) (int, error) {
	// --rm removes the container when it ends; this makes sure, and refuses to report a run whose container stays.
	removeErr := p.remove(spec.Name)

	if err := p.gone(spec.Name); err != nil {
		return 0, errors.Join(err, removeErr)
	}

	stdout.mu.Lock()
	stderr.mu.Lock()

	defer stdout.mu.Unlock()

	defer stderr.mu.Unlock()

	if stdout.over || stderr.over {
		return 0, ErrOutputLimit
	}

	if ctx.Err() != nil {
		return 0, ctx.Err()
	}

	var exit *exec.ExitError

	switch {
	case waitErr == nil:
		return 0, nil
	case errors.As(waitErr, &exit):
		code := exit.ExitCode()

		// 125 is podman's own failure, 126 and 127 are a command that cannot run: the image or the setup is wrong.
		if code == 125 || code == 126 || code == 127 {
			return 0, fmt.Errorf("%w: exit %d: %s", ErrContainer, code, strings.TrimSpace(tailBuf.String()))
		}

		return code, nil
	default:
		return 0, fmt.Errorf("%w: %w", ErrContainer, waitErr)
	}
}

// tail keeps the last bytes written, for an error that must name why podman failed.
type tail struct {
	buf *bytes.Buffer
	max int
}

func (t *tail) Write(b []byte) (int, error) {
	t.buf.Write(b)

	if t.buf.Len() > t.max {
		rest := append([]byte(nil), t.buf.Bytes()[t.buf.Len()-t.max:]...)

		t.buf.Reset()
		t.buf.Write(rest)
	}

	return len(b), nil
}

// callTimeout is how long one call to podman may take besides the run itself: a podman that hangs must not stop the
// only builder.
const defaultCallTimeout = 30 * time.Second

func (p *PodmanRunner) callTimeout() time.Duration {
	if p.CallTimeout > 0 {
		return p.CallTimeout
	}

	return defaultCallTimeout
}

// command makes a short call to podman that ends at its time limit, also when a child of it keeps a pipe open.
func (p *PodmanRunner) command(ctx context.Context, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, p.binary(), args...)

	cmd.WaitDelay = time.Second

	return cmd
}

// Sweep force-removes every container, running or not, that carries this owner's label, and checks that each is gone.
// It is what a builder does before it takes a job: a container that outlived a killed builder holds up to the whole
// memory limit for up to the time limit, beside the next job's.
func (p *PodmanRunner) Sweep(ctx context.Context, owner string) error {
	out, err := p.command(ctx, "ps", "--all", "--filter", "label="+OwnerLabel+"="+owner, "--format", "{{.Names}}").Output()
	if err != nil {
		return fmt.Errorf("podman ps: %w", err)
	}

	for _, name := range strings.Fields(string(out)) {
		if err = p.remove(name); err != nil {
			return err
		}

		if err = p.gone(name); err != nil {
			return err
		}
	}

	return nil
}

// remove force-removes a container by its name; a container that is not there is no error.
func (p *PodmanRunner) remove(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), p.callTimeout())

	defer cancel()

	out, err := p.command(ctx, "rm", "--force", "--ignore", "--time=0", name).CombinedOutput()
	if err != nil {
		return fmt.Errorf("podman rm: %w: %s", err, strings.TrimSpace(string(out)))
	}

	return nil
}

// gone checks that no container of that name exists: `podman container exists` answers 1 for none.
func (p *PodmanRunner) gone(name string) error {
	ctx, cancel := context.WithTimeout(context.Background(), p.callTimeout())

	defer cancel()

	err := p.command(ctx, "container", "exists", name).Run()

	var exit *exec.ExitError

	switch {
	case err == nil:
		return fmt.Errorf("%w: %s", ErrLeftover, name)
	case errors.As(err, &exit) && exit.ExitCode() == 1:
		return nil
	default:
		// No clear answer is no proof: a podman that hangs or fails is the likeliest moment for a container to stay.
		return fmt.Errorf("%w: %s: podman container exists: %w", ErrLeftover, name, err)
	}
}
