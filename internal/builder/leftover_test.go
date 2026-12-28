package builder

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// sweepRunner is a runner that can remove containers: its Sweep fails as many times as it is told to.
type sweepRunner struct {
	mu      sync.Mutex
	runErr  error
	failing int
	owners  []string
}

func (s *sweepRunner) Run(context.Context, Spec) (int, error) {
	return 0, s.runErr
}

func (s *sweepRunner) Sweep(_ context.Context, owner string) error {
	s.mu.Lock()

	defer s.mu.Unlock()

	s.owners = append(s.owners, owner)

	if s.failing > 0 {
		s.failing--

		return ErrLeftover
	}

	return nil
}

func TestContainerArgsMarkTheContainerAsTheOwners(t *testing.T) {
	spec := testSpec()

	spec.Owner = "0123456789abcdef"

	if args := ContainerArgs(spec); !slices.Contains(args, "--label=mndw.builder=0123456789abcdef") {
		t.Errorf("no owner label in %v", args)
	}

	for _, arg := range ContainerArgs(testSpec()) {
		if strings.HasPrefix(arg, "--label") {
			t.Errorf("a label without an owner: %s", arg)
		}
	}
}

// A builder removes the containers of an earlier run of its own before it takes anything, and it does so by its own
// label: a second work folder is a second owner.
func TestNewRemovesTheContainersOfItsOwnerFirstAndRefusesToStartBesideOne(t *testing.T) {
	runner := &sweepRunner{}
	dir := filepath.Join(t.TempDir(), "work")
	opts := Options{WorkDir: dir, Image: "i", Executable: "/bin/true", Runner: runner, Logger: newTestLogger()}

	b, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}

	if len(runner.owners) != 1 || runner.owners[0] != b.owner || b.owner == "" {
		t.Fatalf("owners swept: %v, builder's: %q", runner.owners, b.owner)
	}

	other := opts

	other.WorkDir = filepath.Join(t.TempDir(), "work")

	second, err := New(other)
	if err != nil || second.owner == b.owner {
		t.Fatalf("a second work folder: err = %v", err)
	}

	_ = second.Close()

	_ = b.Close()

	// A container that cannot be removed: no builder, and a plain message.
	runner.failing = 1

	if _, err = New(opts); err == nil || !strings.Contains(err.Error(), "remove it with podman by hand") || strings.Contains(err.Error(), "before the builder starts") ||
		strings.Contains(err.Error(), dir) {
		t.Fatalf("err = %v", err)
	}

	// The failed start did not keep the folder's lock.
	if b, err = New(opts); err != nil {
		t.Fatalf("a start after a failed start: %v", err)
	}

	_ = b.Close()
}

// Two builders on one work folder would remove each other's job folders and containers: the second refuses.
func TestTwoBuildersCannotShareAWorkFolder(t *testing.T) {
	opts := Options{WorkDir: filepath.Join(t.TempDir(), "work"), Image: "i", Executable: "/bin/true", Runner: &sweepRunner{}, Logger: newTestLogger()}

	first, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}

	if _, err = New(opts); err == nil || !strings.Contains(err.Error(), "another builder") {
		t.Fatalf("a second builder on the folder: %v", err)
	}

	_ = first.Close()

	second, err := New(opts)
	if err != nil {
		t.Fatalf("after the first one closed: %v", err)
	}

	_ = second.Close()
}

// After a container that stays, no job is taken until it is gone: the worker does not even ask the service.
func TestNoJobIsTakenWhileAContainerStays(t *testing.T) {
	runner := &sweepRunner{runErr: ErrLeftover}
	b := newTestBuilder(t, runner, true)

	repo := newRepo(t)

	repo.write("a.txt", "x\n")
	repo.commit("one")
	git(t, repo.dir, "tag", "v1")

	if err := b.Ready(context.Background()); err != nil {
		t.Fatalf("a builder that ran nothing: %v", err)
	}

	// The job itself fails in whatever way; what counts is that the container is reported as staying.
	_, _ = b.Run(context.Background(), jobOf(repo, "v1", ""), &fakeReporter{})

	client := NewClient(filepath.Join(t.TempDir(), "none.sock"), "token-token-token-token-token-token")
	worker, err := NewWorker(WorkerOptions{Client: client, Builder: b, Logger: newTestLogger()})
	if err != nil {
		t.Fatal(err)
	}

	runner.failing = 2

	for range 2 {
		// The service is not asked: no error of a call comes back, only "no job".
		if worked, runErr := worker.RunOnce(context.Background()); worked || runErr != nil {
			t.Fatalf("worked = %v err = %v while the container stays", worked, runErr)
		}
	}

	// The container is gone: the next call goes on to ask the service, which is not there in this test.
	if _, err = worker.RunOnce(context.Background()); err == nil {
		t.Fatal("the worker did not ask the service after the container was gone")
	}

	if len(runner.owners) != 4 { // the start, two refusals, one that worked
		t.Fatalf("sweeps: %v", runner.owners)
	}
}

// identityIn is the identity of a work folder, made when it has none.
func identityIn(t *testing.T, dir string) string {
	t.Helper()

	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	f, id, err := lockFolder(dir)
	if err != nil {
		t.Fatal(err)
	}

	_ = f.Close()

	return id
}

// The identity lives in the lock file and goes with the folder: the same through a link and after a move. A file that is
// empty, foreign or cut short gets a new one.
func TestTheIdentityOfAWorkFolderLivesInItsLockFile(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "work")
	id := identityIn(t, dir)

	if !validIdentity(id) {
		t.Fatalf("identity %q", id)
	}

	if again := identityIn(t, dir); again != id {
		t.Fatalf("the identity changed: %q, then %q", id, again)
	}

	link := filepath.Join(t.TempDir(), "link")

	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}

	if viaLink := identityIn(t, link); viaLink != id {
		t.Fatalf("through a link: %q, want %q", viaLink, id)
	}

	moved := filepath.Join(t.TempDir(), "moved")

	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}

	if afterMove := identityIn(t, moved); afterMove != id {
		t.Fatalf("after a move: %q, want %q", afterMove, id)
	}

	if other := identityIn(t, filepath.Join(t.TempDir(), "other")); other == id {
		t.Fatal("two folders have one identity")
	}

	for name, text := range map[string]string{
		"empty":     "",
		"foreign":   "this is not an identity of a builder\n",
		"cut short": id[:7],
		"too long":  id + "00",
		"not hex":   "zzzzzzzzzzzzzzzz\n",
	} {
		if err := os.WriteFile(filepath.Join(moved, "builder.lock"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}

		got := identityIn(t, moved)

		if !validIdentity(got) || got == id {
			t.Fatalf("%s: identity %q", name, got)
		}

		if again := identityIn(t, moved); again != got {
			t.Fatalf("%s: the new identity was not kept: %q, then %q", name, got, again)
		}

		id = got
	}
}
