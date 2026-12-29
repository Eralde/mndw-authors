package jobs

import (
	"regexp"
	"slices"
)

// The archives a build made. The service never opens one in this layer: it keeps the bytes, their size and their
// SHA-256, and the check that follows is somebody else's. What it does decide here is how many there may be, what
// they may be called and how large they may be.
const (
	// MaxArchiveBytes is the largest archive: the rule of the repository index, which refuses a larger one.
	MaxArchiveBytes = 10 << 20
	// MaxArchives is the most archives of one job: one per product target.
	MaxArchives = 3
	// MaxEntryBytes caps the entry printed by the pinned CLI. It contains manifests and catalog text, not archives.
	MaxEntryBytes = 4 << 20

	maxPluginName    = 64
	maxPluginVersion = 64
)

// ArchiveTargets are the product targets of a plugin with a backend, in the order the parts of a result come.
var ArchiveTargets = []string{"aarch64", "mips", "mipsel"}

var (
	pluginNamePattern    = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	pluginVersionPattern = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z.+_-]*$`)
)

// ValidPluginName is the manifest's own rule for a name, with a length cap. The builder reads the name from the
// manifest in the snapshot and builds the archive names from it, so nothing else may reach a command line.
func ValidPluginName(name string) bool {
	return len(name) <= maxPluginName && pluginNamePattern.MatchString(name)
}

// ValidPluginVersion is a version as a name of a file or a line of a page may carry it. Whether it is a version the
// repository accepts is the check that comes after.
func ValidPluginVersion(version string) bool {
	return len(version) <= maxPluginVersion && pluginVersionPattern.MatchString(version)
}

// ArchiveName is the name the CLI gives an archive: the plugin's name, with the target when the plugin has a
// backend. An empty target is a plugin without one.
func ArchiveName(plugin, target string) string {
	if target == "" {
		return plugin + ".zip"
	}

	return plugin + "-" + target + ".zip"
}

// ExpectedTargets are the targets a plugin builds for: all three with a backend, none (one archive) without.
func ExpectedTargets(hasBackend bool) []string {
	if hasBackend {
		return slices.Clone(ArchiveTargets)
	}

	return []string{""}
}

// validTargets says whether a set of targets is a whole set: one archive with no target, or one for each target.
func validTargets(targets []string) bool {
	sorted := slices.Sorted(slices.Values(targets))

	return slices.Equal(sorted, []string{""}) || slices.Equal(sorted, ArchiveTargets)
}

// Archive is a stored archive of a job. Target is empty for a plugin without a backend.
type Archive struct {
	Target string
	Size   int64
	SHA256 string
}

// archiveFile is the name of an archive's file in the job's folder; the target is one of a fixed list.
func archiveFile(target string) string {
	if target == "" {
		return "archive.zip"
	}

	return "archive-" + target + ".zip"
}

// ArchiveFile names the stored file of an archive for Open.
func ArchiveFile(target string) File {
	return File(archiveFile(target))
}

// archiveTarget is the target of an archive's file name, and whether the name is one.
func archiveTarget(file File) (string, bool) {
	for _, target := range append([]string{""}, ArchiveTargets...) {
		if file == ArchiveFile(target) {
			return target, true
		}
	}

	return "", false
}
