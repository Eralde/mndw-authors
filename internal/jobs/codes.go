package jobs

import (
	"maps"
	"slices"
)

// Code is the short, fixed reason a job failed. It is the only failure text that crosses the socket and that is
// stored: a code never holds a path, an address or any text an author or a container wrote. The pages turn a code
// into a sentence (English and Russian) from the catalog.
type Code string

const (
	// CodeNone is the code of a job that did not fail.
	CodeNone Code = ""
	// CodeCanceled: the author or an administrator stopped the job.
	CodeCanceled Code = "canceled"
	// CodeBuilderLost: the builder stopped answering twice in a row.
	CodeBuilderLost Code = "builder-lost"
	// CodeBuilderError: the builder, or its answer, was broken: a protocol or an internal error, not the author's.
	CodeBuilderError Code = "builder-error"
	// CodeTagNotFound: the repository has no tag of that name.
	CodeTagNotFound Code = "tag-not-found"
	// CodeTagNotCommit: the tag does not lead straight to a commit (it points at another tag, a tree or a file).
	CodeTagNotCommit Code = "tag-not-commit"
	// CodeTagMoved: the tag pointed at another commit when the sources were fetched than when it was read.
	CodeTagMoved Code = "tag-moved"
	// CodeHostNotAllowed: the repository, or a redirect, led to a host the build may not reach.
	CodeHostNotAllowed Code = "host-not-allowed"
	// CodeSourceUnavailable: the repository could not be read (not found, private, refused, no answer).
	CodeSourceUnavailable Code = "source-unavailable"
	// CodeSourceTooLarge: the repository is larger than the cap.
	CodeSourceTooLarge Code = "source-too-large"
	// CodeSourceInvalid: the sources break a rule of the snapshot (a link that leaves the tree, a name that
	// cannot be shown, two names that differ only in case, too many files).
	CodeSourceInvalid Code = "source-invalid"
	// CodeFolderNotFound: the plugin folder is not a folder of the sources.
	CodeFolderNotFound Code = "folder-not-found"
	// CodeLockfileMissing: the plugin has no pnpm-lock.yaml.
	CodeLockfileMissing Code = "lockfile-missing"
	// CodeGoSumMissing: the Go backend has dependencies and no go.sum.
	CodeGoSumMissing Code = "go-sum-missing"
	// CodeDependenciesFailed: the locked dependencies could not be installed or downloaded.
	CodeDependenciesFailed Code = "dependencies-failed"
	// CodeDependenciesTooLarge: the dependencies are larger than the cap.
	CodeDependenciesTooLarge Code = "dependencies-too-large"
	// CodeToolchainNotAllowed: a go.mod asks for a newer Go than the build image has (its go line); the build never
	// downloads one. A toolchain line is not an error: the installed Go is used.
	CodeToolchainNotAllowed Code = "toolchain-not-allowed"
	// CodeTimeLimit: a stage took longer than its time limit.
	CodeTimeLimit Code = "time-limit"
	// CodeBuildFailed: the plugin's own build (`mndw zip`) ended with an error, or the plugin has no locked CLI.
	CodeBuildFailed Code = "build-failed"
	// CodeBuildTimeLimit: the build ran longer than its time limit.
	CodeBuildTimeLimit Code = "build-time-limit"
	// CodeBuildOutOfMemory: the build used more memory than it may and the kernel stopped it.
	CodeBuildOutOfMemory Code = "build-out-of-memory"
	// CodeBuildNoRoom: the build filled its work folder.
	CodeBuildNoRoom Code = "build-no-room"
	// CodeBuildNoArchive: the build ended without leaving the archives of the expected names, or what it handed over
	// was not a set of plain files with those names.
	CodeBuildNoArchive Code = "build-no-archive"
	// CodeArchivesTooLarge: an archive, or all of them together, is larger than the limit.
	CodeArchivesTooLarge Code = "archives-too-large"
	// CodeCheckInvalid: the pinned CLI could not make a repository entry from the built archives.
	CodeCheckInvalid Code = "check-invalid"
	// CodeCheckError: the service or its check container could not finish checking the archives.
	CodeCheckError Code = "check-error"
	// CodeCheckLockfileMissing: the archives do not contain the lock file the entry needs.
	CodeCheckLockfileMissing Code = "check-lockfile-missing"
	// CodeCheckTimeLimit: generating the entry took longer than the check stage allows.
	CodeCheckTimeLimit Code = "check-time-limit"
	// CodeCheckArchiveInvalid: an archive did not match the catalog entry's manifest.
	CodeCheckArchiveInvalid Code = "check-archive-invalid"
	// CodeCheckArchiveHash: archive bytes did not match the entry's size or SHA-256.
	CodeCheckArchiveHash Code = "check-archive-hash"
	// CodeCheckNameMismatch: the archive name does not match the registered plugin name.
	CodeCheckNameMismatch Code = "check-name-mismatch"
	// CodeCheckVersionNotNew: the version is not higher than the last waiting or approved version at its level.
	CodeCheckVersionNotNew Code = "check-version-not-new"
	// CodeCheckTagMoved: an earlier successful build of this tag recorded another commit.
	CodeCheckTagMoved Code = "check-tag-moved"
)

var failureCodes = map[Code]bool{
	CodeCanceled:             true,
	CodeBuilderLost:          true,
	CodeBuilderError:         true,
	CodeTagNotFound:          true,
	CodeTagNotCommit:         true,
	CodeTagMoved:             true,
	CodeHostNotAllowed:       true,
	CodeSourceUnavailable:    true,
	CodeSourceTooLarge:       true,
	CodeSourceInvalid:        true,
	CodeFolderNotFound:       true,
	CodeLockfileMissing:      true,
	CodeGoSumMissing:         true,
	CodeDependenciesFailed:   true,
	CodeDependenciesTooLarge: true,
	CodeToolchainNotAllowed:  true,
	CodeTimeLimit:            true,
	CodeBuildFailed:          true,
	CodeBuildTimeLimit:       true,
	CodeBuildOutOfMemory:     true,
	CodeBuildNoRoom:          true,
	CodeBuildNoArchive:       true,
	CodeArchivesTooLarge:     true,
	CodeCheckInvalid:         true,
	CodeCheckError:           true,
	CodeCheckLockfileMissing: true,
	CodeCheckTimeLimit:       true,
	CodeCheckArchiveInvalid:  true,
	CodeCheckArchiveHash:     true,
	CodeCheckNameMismatch:    true,
	CodeCheckVersionNotNew:   true,
	CodeCheckTagMoved:        true,
}

// FailureCodes lists every code a job can fail with, in alphabetical order.
func FailureCodes() []Code {
	return slices.Sorted(maps.Keys(failureCodes))
}

// Valid reports whether c is a failure code of this list. A result with any other code is refused.
func (c Code) Valid() bool {
	return failureCodes[c]
}

// Stage names a step of a running job, as the builder reports it.
type Stage string

const (
	StageResolving    Stage = "resolving"
	StageFetching     Stage = "fetching"
	StageDependencies Stage = "dependencies"
	StageDiffing      Stage = "diffing"
	StageBuilding     Stage = "building"
	StageChecking     Stage = "checking"
)

func (s Stage) valid() bool {
	switch s {
	case "", StageResolving, StageFetching, StageDependencies, StageDiffing, StageBuilding, StageChecking:
		return true
	}

	return false
}
