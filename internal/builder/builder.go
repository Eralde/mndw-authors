// Package builder is the program that fetches a plugin's sources for a job and gives back the commit, the source
// snapshot and the difference to the previous snapshot. It runs as its own Unix user, apart from the service, and
// every step that touches an author's data runs in a fresh container: the host side only starts containers, reads
// bounded output and checks it.
//
// Stages of a job: resolving (which commit the tag points at), fetching (that commit's sources, as a snapshot),
// dependencies (the locked dependencies, installed without scripts) and diffing (against the previous snapshot).
// Resolving and fetching need the build image only for git; dependencies need pnpm and Go from it.
package builder

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/eralde/mndw-authors/internal/builder/egress"
	"github.com/eralde/mndw-authors/internal/jobs"
	"github.com/eralde/mndw-authors/internal/snapshot"
)

const (
	// Hosts besides the repository's own that the dependencies stage may reach.
	npmHost     = "registry.npmjs.org"
	goProxyHost = "proxy.golang.org"
	goSumHost   = "sum.golang.org"

	relayListen = "127.0.0.1:3128"

	devGitConfigTarget = "/mndw/gitconfig"
	devGitConfigText   = "[safe]\n\tdirectory = *\n"
	maxSocket          = 100
)

// inputFileMode is the mode of a file that a container reads (a snapshot, the previous snapshot). The container's user is
// not the builder's user, so "owner only" would lock it out; the folder of the job is closed to other users instead, and
// the files hold what an author published anyway. A process umask is not allowed to take the bits away.
const inputFileMode = 0o644

// createInput makes a new file that a container may read.
func createInput(path string) (*os.File, error) {
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, inputFileMode)
	if err != nil {
		return nil, err //nolint:wrapcheck // the caller adds what the file is for
	}

	if err = file.Chmod(inputFileMode); err != nil {
		_ = file.Close()

		return nil, err //nolint:wrapcheck // see above
	}

	return file, nil
}

var commitPattern = regexp.MustCompile(`^[0-9a-f]{40}\n?$`)

// StageLimits caps the container of one stage.
type StageLimits struct {
	Timeout   time.Duration
	MemoryMiB int
	CPUs      float64
	Pids      int
	WorkMiB   int
}

// Limits are the caps of every stage and of what the builder keeps.
type Limits struct {
	Resolve      StageLimits
	Fetch        StageLimits
	Dependencies StageLimits
	Diff         StageLimits
	Build        StageLimits
	// Check caps the container that inspects the finished archives and writes the repository entry.
	Check StageLimits
	// DependenciesBytes caps the tar of the installed dependencies.
	DependenciesBytes int64
}

// DefaultLimits are the caps unless the builder is started with others.
var DefaultLimits = Limits{
	Resolve:      StageLimits{Timeout: time.Minute, MemoryMiB: 256, CPUs: 1, Pids: 64, WorkMiB: 16},
	Fetch:        StageLimits{Timeout: 5 * time.Minute, MemoryMiB: 1536, CPUs: 1, Pids: 256, WorkMiB: 768},
	Dependencies: StageLimits{Timeout: 5 * time.Minute, MemoryMiB: 2048, CPUs: 2, Pids: 512, WorkMiB: 1024},
	Diff:         StageLimits{Timeout: 2 * time.Minute, MemoryMiB: 1024, CPUs: 1, Pids: 128, WorkMiB: 512},
	// The memory of the build holds the work folder too: a tmpfs is memory, so a full folder plus the programs must fit.
	Build:             StageLimits{Timeout: 15 * time.Minute, MemoryMiB: 4096, CPUs: 2, Pids: 256, WorkMiB: 2048},
	Check:             StageLimits{Timeout: 2 * time.Minute, MemoryMiB: 1024, CPUs: 1, Pids: 128, WorkMiB: 128},
	DependenciesBytes: 512 << 20,
}

// Options configures a builder.
type Options struct {
	// WorkDir holds the folders of the jobs and the stage scripts. It belongs to the builder's user alone.
	WorkDir string
	// SocketDir holds the egress sockets; its paths must stay short (a Unix socket path is limited). Empty means WorkDir.
	SocketDir string
	// Image is the container image of every stage. It is never pulled.
	Image string
	// Executable is this program, mounted into the containers that need the relay. Empty means os.Executable.
	Executable string
	// User is the numeric user inside the containers.
	User string
	// Dev lets a job use a file:// source (mounted read only into the container). Only the builder's --dev flag sets it.
	Dev    bool
	Runner Runner
	Logger *slog.Logger
	Limits Limits
	// Egress adjusts the proxy of a stage; tests use it to give the proxy their own resolver and dialer.
	Egress func(hosts []string) egress.Options
}

// Builder runs the stages.
type Builder struct {
	opts       Options
	scriptsDir string
	// devGitConfig is the file for a development run's Git; empty otherwise.
	devGitConfig string
	// owner is the label of this builder's containers: the identity of its work folder.
	owner string
	// lock holds the work folder for this builder alone, for as long as it lives.
	lock *os.File

	mu sync.Mutex
	// dirty is set when a container could not be shown to be gone after its run: no job is taken until it is.
	dirty bool
}

// Sweeper is a runner that can find and remove the containers of one owner.
type Sweeper interface {
	Sweep(ctx context.Context, owner string) error
}

// New prepares a builder: its folders and the scripts.
func New(opts Options) (*Builder, error) {
	if opts.WorkDir == "" || opts.Image == "" || opts.Runner == nil || opts.Logger == nil {
		return nil, errors.New("builder: a work folder, an image, a runner and a logger are required")
	}

	if opts.Limits == (Limits{}) {
		opts.Limits = DefaultLimits
	}

	if opts.Limits.Check == (StageLimits{}) {
		opts.Limits.Check = DefaultLimits.Check
	}

	if opts.User == "" {
		opts.User = "1000:1000"
	}

	if opts.SocketDir == "" {
		opts.SocketDir = opts.WorkDir
	}

	if opts.Executable == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, fmt.Errorf("builder: find this program: %w", err)
		}

		opts.Executable = exe
	}

	if err := os.MkdirAll(opts.WorkDir, 0o700); err != nil {
		return nil, fmt.Errorf("builder: create the work folder: %w", err)
	}

	b := &Builder{opts: opts, scriptsDir: filepath.Join(opts.WorkDir, "scripts")}

	// Two builders on one work folder would remove each other's job folders and containers: the second one refuses.
	var err error

	if b.lock, b.owner, err = lockFolder(opts.WorkDir); err != nil {
		return nil, err
	}

	if err = b.sweep(context.Background()); err != nil {
		_ = b.Close()

		return nil, err
	}

	if err = removeLeftovers(opts.WorkDir, opts.SocketDir); err != nil {
		_ = b.Close()

		return nil, err
	}

	if err = writeScripts(b.scriptsDir); err != nil {
		_ = b.Close()

		return nil, err
	}

	if opts.Dev {
		b.devGitConfig = filepath.Join(opts.WorkDir, "gitconfig-dev")

		if err = os.WriteFile(b.devGitConfig, []byte(devGitConfigText), 0o644); err != nil { //nolint:gosec // read by the container's user
			_ = b.Close()

			return nil, fmt.Errorf("builder: write the development Git file: %w", err)
		}
	}

	return b, nil
}

// Close lets go of the work folder.
func (b *Builder) Close() error {
	if b.lock == nil {
		return nil
	}

	err := b.lock.Close()

	b.lock = nil

	return err
}

// lockFolder takes the folder's lock file, which stays held until the file is closed or the program ends, and returns
// the identity written in it: the label of the containers of the builder that works in this folder. The identity is
// made once, at random, and goes with the folder when it is moved or reached through a link; no path of the host is in
// it. A file that is empty, foreign or cut short gets a new identity: the identity is written before the first
// container of the folder exists, so a file damaged by a crash has no container to lose.
func lockFolder(dir string) (*os.File, string, error) {
	f, err := os.OpenFile(filepath.Join(dir, "builder.lock"), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, "", fmt.Errorf("builder: open the lock of the work folder: %w", err)
	}

	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()

		return nil, "", errors.New("builder: another builder works in this work folder")
	}

	owner, err := identityOf(f)
	if err != nil {
		_ = f.Close()

		return nil, "", err
	}

	return f, owner, nil
}

// identityLength is the number of hexadecimal digits of an identity.
const identityLength = 16

func identityOf(f *os.File) (string, error) {
	text, err := io.ReadAll(io.LimitReader(f, 256))
	if err != nil {
		return "", fmt.Errorf("builder: read the lock of the work folder: %w", err)
	}

	if id := strings.TrimSuffix(string(text), "\n"); validIdentity(id) {
		return id, nil
	}

	raw := make([]byte, identityLength/2)

	if _, err = rand.Read(raw); err != nil {
		return "", fmt.Errorf("builder: make an identity: %w", err)
	}

	id := hex.EncodeToString(raw)

	if err = f.Truncate(0); err == nil {
		_, err = f.WriteAt([]byte(id+"\n"), 0)
	}

	if err == nil {
		err = f.Sync()
	}

	if err != nil {
		return "", fmt.Errorf("builder: write the identity into the lock of the work folder: %w", err)
	}

	return id, nil
}

func validIdentity(id string) bool {
	if len(id) != identityLength {
		return false
	}

	for _, c := range id {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}

	return true
}

const sweepTimeLimit = 2 * time.Minute

// sweep removes the containers of this builder that an earlier run left behind. A container that cannot be removed is
// an error: starting beside it would put two builds into the memory of one.
func (b *Builder) sweep(ctx context.Context) error {
	sweeper, ok := b.opts.Runner.(Sweeper)

	if !ok {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, sweepTimeLimit)

	defer cancel()

	if err := sweeper.Sweep(ctx, b.owner); err != nil {
		return fmt.Errorf("builder: a container of an earlier run could not be removed (%w): "+
			"remove it with podman by hand", err)
	}

	return nil
}

// Ready says whether a job may be taken. After a container that could not be shown to be gone it removes that
// container first, and while it cannot, it says no.
func (b *Builder) Ready(ctx context.Context) error {
	b.mu.Lock()

	defer b.mu.Unlock()

	if !b.dirty {
		return nil
	}

	if err := b.sweep(ctx); err != nil {
		return err
	}

	b.dirty = false

	return nil
}

func (b *Builder) markLeftover() {
	b.mu.Lock()

	b.dirty = true

	b.mu.Unlock()
}

var (
	jobFolderName  = regexp.MustCompile(`^job-[0-9]+$`)
	egressSockName = regexp.MustCompile(`^e[0-9a-f]{8}\.sock$`)
)

// removeLeftovers removes what an earlier run of this program left when it was killed: the folders of its jobs
// ("job-<number>") in the work folder and its egress sockets ("e<8 hex digits>.sock") in the socket folder. Only names
// of exactly that form are touched, and only directly inside those two folders; there is one builder per work folder.
func removeLeftovers(workDir, socketDir string) error {
	if err := removeMatching(workDir, jobFolderName, true); err != nil {
		return err
	}

	return removeMatching(socketDir, egressSockName, false)
}

func removeMatching(dir string, pattern *regexp.Regexp, folders bool) error {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("builder: read %s: %w", filepath.Base(dir), err)
	}

	for _, entry := range entries {
		if !pattern.MatchString(entry.Name()) || entry.IsDir() != folders {
			continue
		}

		if err = os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return fmt.Errorf("builder: remove a leftover of an earlier run: %w", err)
		}
	}

	return nil
}

// Reporter is where a job's progress goes: to the service, during a run.
type Reporter interface {
	// Stage tells the service which stage runs now; a lease that is gone is an error and the job stops.
	Stage(ctx context.Context, stage jobs.Stage) error
	// Commit records the commit the tag led to; it is called once.
	Commit(ctx context.Context, commit string) error
	// Log adds a piece of a stage's log.
	Log(text string)
	// Previous downloads the previous snapshot into dst and returns its size and SHA-256 as the service sent them.
	Previous(ctx context.Context, dst io.Writer) (int64, string, error)
}

// Output is what a job gave. Its files are in the job's folder until Close.
type Output struct {
	Commit         string
	SnapshotPath   string
	SnapshotSize   int64
	SnapshotSHA256 string
	Summary        snapshot.Summary
	// DependenciesPath is the tar of the installed dependencies; the build stage unpacks it next to the snapshot.
	DependenciesPath string
	Diff             *Diff
	// PluginName and PluginVersion are read from the manifest in the snapshot; Archives are what the build made, a file
	// each in the job's folder.
	PluginName    string
	PluginVersion string
	// EntryPath is the catalog entry made by the pinned CLI in the isolated check stage.
	EntryPath string
	Archives  []Archive

	dir string
}

// Close removes the job's folder.
func (o *Output) Close() error {
	return os.RemoveAll(o.dir)
}

// Failure is a job that ended in a normal failure: a code of the list and nothing else. Anything that is not a Failure
// is an error of the builder itself.
type Failure struct {
	Code jobs.Code
}

func (f *Failure) Error() string {
	return "the job failed: " + string(f.Code)
}

func fail(code jobs.Code) error {
	return &Failure{Code: code}
}

// Run runs the stages of one job and returns its output. The job's folder is made new and is removed on every failure.
func (b *Builder) Run(ctx context.Context, spec jobs.Spec, rep Reporter) (*Output, error) {
	return b.run(ctx, spec, rep, true)
}

// run is Run; a test of the stages before the build, which need no plugin to build, stops after the difference.
func (b *Builder) run(ctx context.Context, spec jobs.Spec, rep Reporter, build bool) (*Output, error) {
	source, err := jobs.ParseSource(spec.SourceURL, b.opts.Dev)
	if err != nil {
		return nil, fail(jobs.CodeSourceInvalid)
	}

	if jobs.ValidateTag(spec.Tag) != nil {
		return nil, fail(jobs.CodeSourceInvalid)
	}

	folder, err := jobs.CleanFolder(spec.Folder)
	if err != nil {
		return nil, fail(jobs.CodeFolderNotFound)
	}

	dir := filepath.Join(b.opts.WorkDir, "job-"+strconv.FormatInt(spec.ID, 10))

	if err = os.RemoveAll(dir); err != nil {
		return nil, fmt.Errorf("builder: clear the job folder: %w", err)
	}

	if err = os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("builder: create the job folder: %w", err)
	}

	out := &Output{dir: dir}

	defer func() {
		if err != nil {
			_ = out.Close()
		}
	}()

	run := &jobRun{b: b, spec: spec, source: source, folder: folder, rep: rep, dir: dir, out: out}

	if err = run.resolve(ctx); err != nil {
		return nil, err
	}

	if err = run.fetch(ctx); err != nil {
		return nil, err
	}

	if err = run.dependencies(ctx); err != nil {
		return nil, err
	}

	if err = run.diff(ctx); err != nil {
		return nil, err
	}

	if !build {
		return out, nil
	}

	if err = run.build(ctx); err != nil {
		return nil, err
	}

	if err = run.check(ctx); err != nil {
		return nil, err
	}

	return out, nil
}

type jobRun struct {
	b      *Builder
	spec   jobs.Spec
	source jobs.Source
	folder string
	rep    Reporter
	dir    string
	out    *Output
	// proxy is the proxy of the stage that runs now.
	proxy *egress.Proxy
}

// gitConfig is the Git configuration of the fetch stages, as environment pairs. It is the whole configuration: no
// file of the system or the user is read. Protocols other than https are refused, and file only for a development
// run; hooks, submodules, LFS and credential helpers are off; every object is checked on its way in.
func gitConfig(dev bool) [][2]string {
	pairs := [][2]string{
		{"protocol.allow", "never"},
		{"protocol.https.allow", "always"},
		{"core.hooksPath", "/dev/null"},
		{"core.fsmonitor", "false"},
		{"core.protectNTFS", "true"},
		{"core.protectHFS", "true"},
		{"transfer.fsckObjects", "true"},
		{"fetch.fsckObjects", "true"},
		{"fetch.recurseSubmodules", "false"},
		{"submodule.recurse", "false"},
		{"protocol.version", "2"},
		{"http.followRedirects", "initial"},
		{"http.lowSpeedLimit", "1000"},
		{"http.lowSpeedTime", "60"},
		{"http.sslVerify", "true"},
		{"credential.helper", ""},
		{"gc.auto", "0"},
		{"core.logAllRefUpdates", "false"},
	}

	if dev {
		pairs = append(pairs, [2]string{"protocol.file.allow", "always"})
	}

	return pairs
}

// gitGlobal is the user-level Git configuration: none. A development source is a folder of the builder's own user,
// which looks foreign inside a container, and Git takes "safe.directory" from the user level only: there the builder
// mounts a file that allows it.
func gitGlobal(dev bool) string {
	if dev {
		return devGitConfigTarget
	}

	return "/dev/null"
}

func (r *jobRun) baseEnv() map[string]string {
	env := map[string]string{
		"HOME":                "/work/home",
		"TMPDIR":              "/work/tmp",
		"LC_ALL":              "C",
		"GIT_CONFIG_NOSYSTEM": "1",
		"GIT_CONFIG_GLOBAL":   gitGlobal(r.b.opts.Dev),
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_ATTR_NOSYSTEM":   "1",
		"GIT_ASKPASS":         "/bin/false",
	}

	pairs := gitConfig(r.b.opts.Dev)

	env["GIT_CONFIG_COUNT"] = strconv.Itoa(len(pairs))

	for i, pair := range pairs {
		env["GIT_CONFIG_KEY_"+strconv.Itoa(i)] = pair[0]
		env["GIT_CONFIG_VALUE_"+strconv.Itoa(i)] = pair[1]
	}

	return env
}

func proxyEnv(env map[string]string) {
	proxy := "http://" + relayListen

	for _, name := range []string{"HTTPS_PROXY", "https_proxy", "HTTP_PROXY", "http_proxy"} {
		env[name] = proxy
	}

	env["NO_PROXY"] = ""
	env["no_proxy"] = ""
}

// dependenciesEnv is the environment of the dependencies stage for pnpm and Go. What really keeps an author's files
// from running code or choosing a host is not here:
//
//   - scripts and the pnpmfile are stopped by the command line (--ignore-scripts, --ignore-pnpmfile). The environment
//     alone is not enough: with only "npm_config_ignore_scripts=true", pnpm 11.29.1 and 12.23.0 ran a preinstall script
//     and a .pnpmfile.cjs of the project; with the flags nothing ran in pnpm 10.34.10, 11.29.1 or 12.23.0. So no
//     npm_config_* setting is relied on, and none is set;
//   - the registry is stopped by the proxy, which lets only the three hosts of this stage through: in pnpm 10.34.10 a
//     "registries.default" in the project's pnpm-workspace.yaml wins even over --registry, so another host is asked for
//     and refused at the proxy, not here;
//   - a committed node_modules cannot replace the locked packages because the snapshot rules refuse that name.
//
// What this function sets is what is true without a flag: no other package manager downloaded by corepack, and Go's own
// settings (no go.env, no workspace, no toolchain download, the module proxy and checksum database fixed, caches in the
// work folder).
func dependenciesEnv(env map[string]string) {
	for name, value := range map[string]string{
		"CI":                       "true",
		"COREPACK_ENABLE_NETWORK":  "0",
		"COREPACK_ENABLE_AUTO_PIN": "0",
		"COREPACK_HOME":            "/work/corepack",
		"NODE_OPTIONS":             "",
		"PNPM_HOME":                "/work/pnpm-home",
		"GOENV":                    "off",
		"GOFLAGS":                  "-mod=readonly",
		"GOPROXY":                  "https://proxy.golang.org",
		"GOSUMDB":                  "sum.golang.org",
		"GOPRIVATE":                "",
		"GONOSUMDB":                "",
		"GONOPROXY":                "",
		"GOINSECURE":               "",
		"GOWORK":                   "off",
		"GOTOOLCHAIN":              "local",
		"GOMODCACHE":               "/work/gomod",
		"GOCACHE":                  "/work/gocache",
		"GOPATH":                   "/work/gopath",
		"CGO_ENABLED":              "0",
	} {
		env[name] = value
	}
}

func randomName() string {
	raw := make([]byte, 4)

	_, _ = rand.Read(raw)

	return hex.EncodeToString(raw)
}

// stage describes one container run.
type stage struct {
	name   string
	script string
	args   []string
	limits StageLimits
	hosts  []string // reachable hosts through the egress proxy; none means no relay
	// workExec lets the stage run programs from /work; only the build stage needs it.
	workExec bool
	mounts   []Mount
	env      func(map[string]string)
	stdout   io.Writer
	maxOut   int64
}

// execute runs a stage and returns the exit code of its script and the egress counters.
func (r *jobRun) execute(ctx context.Context, st stage) (int, egress.Stats, error) {
	env := r.baseEnv()

	if st.env != nil {
		st.env(env)
	}

	mounts := append([]Mount{{Source: r.b.scriptsDir, Target: "/mndw/scripts"}}, st.mounts...)

	if r.b.opts.Dev {
		mounts = append(mounts, Mount{Source: r.b.devGitConfig, Target: devGitConfigTarget})
	}

	command := []string{"sh", "/mndw/scripts/" + st.script}

	command = append(command, st.args...)

	var proxy *egress.Proxy

	if len(st.hosts) > 0 {
		socket, stop, err := r.startEgress(st.hosts)
		if err != nil {
			return 0, egress.Stats{}, err
		}

		defer stop()

		proxy = r.proxy

		proxyEnv(env)

		mounts = append(mounts,
			Mount{Source: r.b.opts.Executable, Target: "/mndw/builder"},
			Mount{Source: socket, Target: "/mndw/egress.sock"},
		)
		command = append([]string{"/mndw/builder", "relay", "--listen", relayListen, "--socket", "/mndw/egress.sock", "--"}, command...)
	}

	logw := &stageLog{rep: r.rep}

	defer logw.Close()

	spec := Spec{
		Name:     "mndw-build-" + strconv.FormatInt(r.spec.ID, 10) + "-" + st.name + "-" + randomName(),
		Image:    r.b.opts.Image,
		Command:  command,
		Env:      env,
		Mounts:   mounts,
		User:     r.b.opts.User,
		WorkExec: st.workExec,
		Owner:    r.b.owner,
		Limits: ContainerLimits{
			Timeout:   st.limits.Timeout,
			MemoryMiB: st.limits.MemoryMiB,
			CPUs:      st.limits.CPUs,
			Pids:      st.limits.Pids,
			WorkMiB:   st.limits.WorkMiB,
			MaxStdout: st.maxOut,
			// The whole log is read: the stage log keeps its beginning and its end, whatever lies between.
			MaxStderr: math.MaxInt64,
		},
		Stdout: st.stdout,
		Stderr: logw,
	}

	code, err := r.b.opts.Runner.Run(ctx, spec)

	if errors.Is(err, ErrLeftover) {
		r.b.markLeftover()
	}

	var stats egress.Stats

	if proxy != nil {
		stats = proxy.Stats()
	}

	return code, stats, err
}

// startEgress opens the proxy of one stage on a Unix socket that only this stage's container gets. The returned
// function stops the proxy, waits for its handlers and removes the socket.
func (r *jobRun) startEgress(hosts []string) (string, func(), error) {
	opts := egress.Options{Logger: r.b.opts.Logger}

	if r.b.opts.Egress != nil {
		opts = r.b.opts.Egress(hosts)
	}

	opts.Hosts = hosts

	proxy, err := egress.New(opts)
	if err != nil {
		return "", nil, fmt.Errorf("builder: start the proxy: %w", err)
	}

	socket := filepath.Join(r.b.opts.SocketDir, "e"+randomName()+".sock")

	if len(socket) > maxSocket {
		return "", nil, errors.New("builder: the socket folder path is too long for a Unix socket")
	}

	ln, err := net.Listen("unix", socket)
	if err != nil {
		return "", nil, fmt.Errorf("builder: open the egress socket: %w", err)
	}

	// The container's user is not the builder's: the socket's own mode lets it connect, the folder keeps everyone else out.
	if err = os.Chmod(socket, 0o666); err != nil { //nolint:gosec // see above
		_ = ln.Close()

		return "", nil, fmt.Errorf("builder: set the egress socket mode: %w", err)
	}

	var wg sync.WaitGroup

	wg.Add(1)

	go func() {
		defer wg.Done()

		_ = proxy.Serve(ln)
	}()

	r.proxy = proxy

	stop := func() {
		proxy.Close()

		_ = ln.Close()

		wg.Wait()

		_ = os.Remove(socket)
	}

	return socket, stop, nil
}

func (r *jobRun) mapExit(code int, st egress.Stats, table map[int]jobs.Code, generic jobs.Code) error {
	if code == 0 {
		return nil
	}

	mapped, known := table[code]

	if !known {
		mapped = generic
	}

	// A refusal of the proxy is the likeliest reason a read failed; a specific answer of the script stays.
	if st.Refused() > 0 && (mapped == jobs.CodeSourceUnavailable || mapped == jobs.CodeDependenciesFailed) {
		mapped = jobs.CodeHostNotAllowed
	}

	return fail(mapped)
}

// runError turns a failure of the run itself into a failure of the job (a time limit) or an error of the builder.
func runError(err error) error {
	switch {
	case errors.Is(err, ErrTimeout):
		return fail(jobs.CodeTimeLimit)
	default:
		return err
	}
}

func (r *jobRun) resolve(ctx context.Context) error {
	if err := r.rep.Stage(ctx, jobs.StageResolving); err != nil {
		return err
	}

	var stdout limitedBuffer

	stdout.max = 128

	st := stage{
		name:   "resolve",
		script: "resolve.sh",
		args:   []string{r.source.URL, r.spec.Tag},
		limits: r.b.opts.Limits.Resolve,
		stdout: &stdout,
		maxOut: 128,
		env:    nil,
	}

	r.addSource(&st)

	code, stats, err := r.execute(ctx, st)
	if err != nil {
		return runError(err)
	}

	table := map[int]jobs.Code{
		exitTagNotFound:  jobs.CodeTagNotFound,
		exitUnavailable:  jobs.CodeSourceUnavailable,
		exitBadArguments: jobs.CodeTagNotCommit,
	}

	if err = r.mapExit(code, stats, table, jobs.CodeSourceUnavailable); err != nil {
		return err
	}

	if !commitPattern.Match(stdout.Bytes()) {
		return fail(jobs.CodeTagNotCommit)
	}

	commit := string(stdout.Bytes()[:40])

	if err = r.rep.Commit(ctx, commit); err != nil {
		return err
	}

	r.out.Commit = commit

	return nil
}

// addSource gives a stage its way to the repository: the egress proxy for an https address, a read-only mount of the
// repository for a development run's file address.
func (r *jobRun) addSource(st *stage) {
	if r.source.Local {
		path := r.source.URL[len("file://"):]

		st.mounts = append(st.mounts, Mount{Source: path, Target: path})

		return
	}

	st.hosts = []string{r.source.Host}
}

// limitedBuffer keeps what a container prints on stdout when that is a short answer (a commit).
type limitedBuffer struct {
	buf []byte
	max int
}

func (l *limitedBuffer) Write(p []byte) (int, error) {
	if len(l.buf)+len(p) > l.max {
		return 0, ErrOutputLimit
	}

	l.buf = append(l.buf, p...)

	return len(p), nil
}

func (l *limitedBuffer) Bytes() []byte {
	return l.buf
}

func (r *jobRun) fetch(ctx context.Context) error {
	if err := r.rep.Stage(ctx, jobs.StageFetching); err != nil {
		return err
	}

	r.out.SnapshotPath = filepath.Join(r.dir, "snapshot.tar")

	file, err := createInput(r.out.SnapshotPath)
	if err != nil {
		return fmt.Errorf("builder: create the snapshot file: %w", err)
	}

	digest := sha256.New()
	counter := &countWriter{}
	reader, writer := io.Pipe()
	done := make(chan error, 1)

	go func() {
		sum, rewriteErr := snapshot.Rewrite(io.MultiWriter(file, digest, counter), reader, r.spec.Limits.Snapshot)

		r.out.Summary = sum

		if rewriteErr != nil {
			// The container is killed by its next write failing.
			_ = reader.CloseWithError(rewriteErr)
		} else {
			// git archive pads its output after the end of the tar; the rest is read and dropped.
			_, _ = io.Copy(io.Discard, reader)
		}

		done <- rewriteErr
	}()

	maxTar := r.spec.Limits.Snapshot.MaxBytes + int64(r.spec.Limits.Snapshot.MaxEntries)*8192 + 2<<20

	st := stage{
		name:   "fetch",
		script: "fetch.sh",
		args:   []string{r.source.URL, r.spec.Tag, r.out.Commit},
		limits: r.b.opts.Limits.Fetch,
		stdout: writer,
		maxOut: maxTar,
	}

	r.addSource(&st)

	code, stats, runErr := r.execute(ctx, st)

	_ = writer.Close()

	rewriteErr := <-done

	if closeErr := file.Close(); closeErr != nil && rewriteErr == nil {
		rewriteErr = closeErr
	}

	// A snapshot that breaks a rule ends the stage by closing its stdout: the container's write then fails, and the rule
	// is the reason, not that failure.
	if errors.Is(rewriteErr, snapshot.ErrTooLarge) {
		return fail(jobs.CodeSourceTooLarge)
	}

	if errors.Is(rewriteErr, snapshot.ErrInvalid) {
		return fail(jobs.CodeSourceInvalid)
	}

	if runErr != nil && !errors.Is(runErr, ErrOutputLimit) {
		return runError(runErr)
	}

	table := map[int]jobs.Code{
		exitTagNotCommit: jobs.CodeTagNotCommit,
		exitTagMoved:     jobs.CodeTagMoved,
		exitNoRoom:       jobs.CodeSourceTooLarge,
		exitUnavailable:  jobs.CodeSourceUnavailable,
	}

	if err = r.mapExit(code, stats, table, jobs.CodeSourceUnavailable); err != nil && rewriteErr == nil {
		return err
	}

	switch {
	case rewriteErr != nil:
		return fail(jobs.CodeSourceUnavailable)
	case errors.Is(runErr, ErrOutputLimit):
		return fail(jobs.CodeSourceTooLarge)
	case err != nil:
		return err
	}

	r.out.SnapshotSize = counter.n
	r.out.SnapshotSHA256 = hex.EncodeToString(digest.Sum(nil))

	if !r.out.Summary.HasDir(r.folder) {
		return fail(jobs.CodeFolderNotFound)
	}

	return nil
}

type countWriter struct {
	n int64
}

func (c *countWriter) Write(p []byte) (int, error) {
	c.n += int64(len(p))

	return len(p), nil
}

func (r *jobRun) dependencies(ctx context.Context) error {
	if err := r.rep.Stage(ctx, jobs.StageDependencies); err != nil {
		return err
	}

	r.out.DependenciesPath = filepath.Join(r.dir, "dependencies.tar")

	file, err := createInput(r.out.DependenciesPath)
	if err != nil {
		return fmt.Errorf("builder: create the dependencies file: %w", err)
	}

	folder := r.folder

	if folder == "" {
		folder = "."
	}

	st := stage{
		name:   "dependencies",
		script: "dependencies.sh",
		args:   []string{folder},
		limits: r.b.opts.Limits.Dependencies,
		hosts:  []string{npmHost, goProxyHost, goSumHost},
		mounts: []Mount{{Source: r.out.SnapshotPath, Target: "/mndw/in/source.tar"}},
		env:    dependenciesEnv,
		stdout: file,
		maxOut: r.b.opts.Limits.DependenciesBytes,
	}

	code, stats, runErr := r.execute(ctx, st)

	closeErr := file.Close()

	if runErr != nil {
		if errors.Is(runErr, ErrOutputLimit) {
			return fail(jobs.CodeDependenciesTooLarge)
		}

		return runError(runErr)
	}

	if closeErr != nil {
		return fmt.Errorf("builder: write the dependencies file: %w", closeErr)
	}

	table := map[int]jobs.Code{
		exitNoRoom:          jobs.CodeDependenciesTooLarge,
		exitLockfileMissing: jobs.CodeLockfileMissing,
		exitGoSumMissing:    jobs.CodeGoSumMissing,
		exitInstallFailed:   jobs.CodeDependenciesFailed,
		exitDownloadFailed:  jobs.CodeDependenciesFailed,
		exitToolchain:       jobs.CodeToolchainNotAllowed,
		exitUnpackFailed:    jobs.CodeBuilderError,
	}

	return r.mapExit(code, stats, table, jobs.CodeDependenciesFailed)
}
