package builder

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"

	"github.com/eralde/mndw-authors/internal/jobs"
)

const (
	// maxManifestFile caps the manifest and package.json the stage reads from the snapshot.
	maxManifestFile = 1 << 20
	// archiveStreamSlack is what a tar of at most three archives adds to their size: headers, padding, the end.
	archiveStreamSlack = 64 << 10
)

var (
	errNoArchive        = errors.New("the build handed back no usable archive")
	errArchivesTooLarge = errors.New("the archives are larger than the limit")
)

// Archive is a file the build made, kept in the job's folder under a name of the builder's own.
type Archive struct {
	// Target is empty for a plugin without a backend.
	Target string
	Path   string
	Size   int64
	SHA256 string
}

// pluginFacts are what the build stage takes from the snapshot's own files, not from the container: the name the
// archives are called after, the version, and whether the plugin builds a backend (then there is one archive per target).
type pluginFacts struct {
	name       string
	version    string
	hasBackend bool
}

// readFacts reads manifest.json and package.json of the plugin folder from the snapshot (the builder's own canonical
// tar). Both must be plain files; the names are taken by their exact keys, as the CLI's JSON.parse reads them, so that
// the name the stage expects is the name the CLI writes.
func readFacts(snapshotPath, folder string) (pluginFacts, error) {
	file, err := os.Open(snapshotPath)
	if err != nil {
		return pluginFacts{}, fmt.Errorf("builder: open the snapshot: %w", err)
	}

	defer func() { _ = file.Close() }()

	want := map[string][]byte{path.Join(folder, "manifest.json"): nil, path.Join(folder, "package.json"): nil}
	reader := tar.NewReader(file)

	for {
		header, nextErr := reader.Next()

		if errors.Is(nextErr, io.EOF) {
			break
		}

		if nextErr != nil {
			return pluginFacts{}, fmt.Errorf("builder: read the snapshot: %w", nextErr)
		}

		if _, ok := want[header.Name]; !ok || header.Typeflag != tar.TypeReg || header.Size > maxManifestFile {
			continue
		}

		if want[header.Name], err = io.ReadAll(reader); err != nil {
			return pluginFacts{}, fmt.Errorf("builder: read the snapshot: %w", err)
		}
	}

	var facts pluginFacts

	manifest := want[path.Join(folder, "manifest.json")]

	if manifest == nil {
		return pluginFacts{}, errors.New("no manifest.json")
	}

	fields, err := object(manifest)
	if err != nil || json.Unmarshal(fields["name"], &facts.name) != nil || json.Unmarshal(fields["version"], &facts.version) != nil ||
		!jobs.ValidPluginName(facts.name) || !jobs.ValidPluginVersion(facts.version) {
		return pluginFacts{}, errors.New("manifest.json has no usable name and version")
	}

	if pkg := want[path.Join(folder, "package.json")]; pkg != nil {
		var readable bool

		if facts.hasBackend, readable = backendScript(pkg); !readable {
			return pluginFacts{}, errors.New("package.json cannot be read")
		}
	}

	return facts, nil
}

func object(data []byte) (map[string]json.RawMessage, error) {
	var fields map[string]json.RawMessage

	if err := json.Unmarshal(data, &fields); err != nil || fields == nil {
		return nil, errors.New("not a JSON object")
	}

	return fields, nil
}

// backendScript says whether package.json names a backend build script (mndw.backendBuildScript, a non-empty string),
// which is what makes `mndw zip --target all` build one archive per target; and whether the file reads at all.
func backendScript(data []byte) (hasBackend, ok bool) {
	fields, err := object(data)
	if err != nil {
		return false, false
	}

	var script string

	block, _ := object(fields["mndw"])

	if json.Unmarshal(block["backendBuildScript"], &script) != nil {
		return false, true
	}

	return script != "", true
}

// buildEnv is the whole environment of the build: what the image sets (PATH, the caches in /work), the work folders,
// and the Go settings of the dependencies stage with the module proxy and the checksum database turned off. Nothing of
// the builder or the server is in it, no Git setting, no proxy.
func buildEnv(env map[string]string) {
	clear(env)
	dependenciesEnv(env)

	env["HOME"] = "/work/home"
	env["TMPDIR"] = "/work/tmp"
	env["LC_ALL"] = "C"
	// The dependencies stage fetches through a proxy; the build has none, so Go may use what is in the cache and nothing else.
	env["GOPROXY"] = "off"
	env["GOSUMDB"] = "off"
}

func (r *jobRun) build(ctx context.Context) error {
	if err := r.rep.Stage(ctx, jobs.StageBuilding); err != nil {
		return err
	}

	facts, err := readFacts(r.out.SnapshotPath, r.folder)
	if err != nil {
		r.rep.Log("The plugin folder needs a manifest.json with a name and a version, and a package.json that reads, " +
			"both plain files.\n")

		return fail(jobs.CodeBuildFailed)
	}

	r.out.PluginName = facts.name
	r.out.PluginVersion = facts.version

	targets := jobs.ExpectedTargets(facts.hasBackend)
	byName := make(map[string]string, len(targets))
	names := make([]string, 0, len(targets))

	for _, target := range targets {
		name := jobs.ArchiveName(facts.name, target)

		byName[name] = target

		names = append(names, name)
	}

	folder := r.folder

	if folder == "" {
		folder = "."
	}

	reader, writer := io.Pipe()
	done := make(chan error, 1)
	archives := []Archive{}

	go func() {
		var collectErr error

		archives, collectErr = collectArchives(reader, r.dir, byName)

		if collectErr != nil {
			// The container is stopped by its next write failing.
			_ = reader.CloseWithError(collectErr)
		} else {
			_, _ = io.Copy(io.Discard, reader)
		}

		done <- collectErr
	}()

	st := stage{
		name:     "build",
		script:   "build.sh",
		args:     append([]string{folder}, names...),
		limits:   r.b.opts.Limits.Build,
		mounts:   []Mount{{Source: r.out.SnapshotPath, Target: "/mndw/in/source.tar"}, {Source: r.out.DependenciesPath, Target: "/mndw/in/deps.tar"}},
		env:      buildEnv,
		stdout:   writer,
		maxOut:   jobs.MaxArchives*jobs.MaxArchiveBytes + archiveStreamSlack,
		workExec: true,
	}

	code, stats, runErr := r.execute(ctx, st)

	_ = writer.Close()

	collectErr := <-done

	// A file that the builder could not write is its own error, whatever the container did.
	if collectErr != nil && !errors.Is(collectErr, errNoArchive) && !errors.Is(collectErr, errArchivesTooLarge) {
		r.b.opts.Logger.Error("builder: an archive could not be kept", "job", r.spec.ID, "err", collectErr)

		return collectErr
	}

	switch {
	case errors.Is(runErr, ErrTimeout):
		return fail(jobs.CodeBuildTimeLimit)
	case errors.Is(collectErr, errArchivesTooLarge):
		return fail(jobs.CodeArchivesTooLarge)
	case collectErr != nil && runErr != nil:
		// The stream broke a rule and that stopped the container: the rule is the reason.
		return fail(jobs.CodeBuildNoArchive)
	case errors.Is(runErr, ErrOutputLimit):
		return fail(jobs.CodeArchivesTooLarge)
	case runErr != nil:
		return runErr
	}

	// A kill by the kernel shows as the container's own exit 137: nothing of podman's can say more once the container
	// is gone, and the script has already said 62 when it lived to see the count.
	table := map[int]jobs.Code{
		exitNoRoom:       jobs.CodeBuildNoRoom,
		exitOutOfMemory:  jobs.CodeBuildOutOfMemory,
		exitNoArchive:    jobs.CodeBuildNoArchive,
		exitKilled:       jobs.CodeBuildOutOfMemory,
		exitUnpackFailed: jobs.CodeBuilderError,
	}

	if err = r.mapExit(code, stats, table, jobs.CodeBuildFailed); err != nil {
		return err
	}

	if collectErr != nil || len(archives) != len(names) {
		return fail(jobs.CodeBuildNoArchive)
	}

	r.out.Archives = archives

	return nil
}

// collectArchives reads the build's tar as hostile: only plain files, only the names the stage asked for, each once, each
// under the cap and all together under theirs. Every file is written under a name the builder picks, never a name from
// the tar, and nothing of the tar is unpacked anywhere else.
func collectArchives(src io.Reader, dir string, byName map[string]string) ([]Archive, error) {
	reader := tar.NewReader(src)
	seen := map[string]bool{}
	archives := make([]Archive, 0, len(byName))

	var total int64

	for {
		header, err := reader.Next()

		if errors.Is(err, io.EOF) {
			return archives, nil
		}

		if err != nil {
			return nil, fmt.Errorf("%w: %w", errNoArchive, err)
		}

		target, wanted := byName[header.Name]

		switch {
		case !wanted || seen[header.Name] || header.Typeflag != tar.TypeReg || header.Size < 1:
			return nil, errNoArchive
		case header.Size > jobs.MaxArchiveBytes || total+header.Size > jobs.MaxArchives*jobs.MaxArchiveBytes:
			return nil, errArchivesTooLarge
		}

		seen[header.Name] = true
		total += header.Size

		archive, err := keepArchive(reader, filepath.Join(dir, string(jobs.ArchiveFile(target))), header.Size)
		if err != nil {
			return nil, err
		}

		archive.Target = target
		archives = append(archives, archive)
	}
}

// failedWrite remembers the error of a write to the disk, to tell it from an error of the stream that is read.
type failedWrite struct {
	w   io.Writer
	err error
}

func (f *failedWrite) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)

	if err != nil {
		f.err = err
	}

	return n, err
}

// keepArchive writes the next member of the tar to a new file and reports its size and SHA-256.
func keepArchive(src io.Reader, name string, size int64) (Archive, error) {
	file, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return Archive{}, fmt.Errorf("builder: create an archive file: %w", err)
	}

	digest := sha256.New()
	disk := &failedWrite{w: file}
	n, copyErr := io.Copy(io.MultiWriter(disk, digest), io.LimitReader(src, size))

	closeErr := file.Close()

	// The builder's own disk is the builder's fault, not the author's: it is not an archive that is missing.
	if disk.err != nil || closeErr != nil {
		return Archive{}, fmt.Errorf("builder: write an archive file: %w", errors.Join(disk.err, closeErr))
	}

	if copyErr != nil || n != size {
		return Archive{}, errNoArchive
	}

	return Archive{Path: name, Size: n, SHA256: hex.EncodeToString(digest.Sum(nil))}, nil
}
