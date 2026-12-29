package plugins

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/eralde/mndw-authors/internal/jobs"
	"github.com/eralde/mndw/daemon/contracts-go/jsondoc"
	"github.com/eralde/mndw/daemon/contracts-go/repository"
)

const checkFailed = "check-failed"

const (
	maxCheckedVersion = 64
	maxCheckedLevel   = 32
	buildImageLevel   = "0.8"
	// Successful jobs get an hour to leave checking; there is no separate retry counter to keep.
	checkTimeout = time.Hour
)

type checkedSubmission struct {
	id       int64
	account  int64
	plugin   int64
	job      int64
	lang     string
	name     string
	source   string
	folder   string
	license  string
	tag      string
	commit   string
	builtFor string
	version  string
}

type checkedResult struct {
	version  repository.Version
	archives []jobs.CheckedArchive
}

type checkProblem struct {
	code jobs.Code
	err  error
}

func (p checkProblem) Error() string {
	if p.err != nil {
		return fmt.Sprintf("%s: %v", p.code, p.err)
	}

	return string(p.code)
}

func (p checkProblem) Unwrap() error {
	return p.err
}

func (s *Service) checkReady(ctx context.Context) error {
	rows, err := s.db.DB().QueryContext(ctx,
		`SELECT s.id FROM plugin_submissions s JOIN build_jobs j ON j.id = s.job_id
		WHERE s.outcome IS NULL AND s.check_state IN ('', 'checking') AND j.state = 'succeeded' ORDER BY s.id`)
	if err != nil {
		return fmt.Errorf("plugins: list submissions to check: %w", err)
	}

	var ids []int64

	for rows.Next() {
		var id int64

		if err = rows.Scan(&id); err != nil {
			_ = rows.Close()

			return fmt.Errorf("plugins: read a submission to check: %w", err)
		}

		ids = append(ids, id)
	}

	if err = rows.Err(); err != nil {
		_ = rows.Close()

		return fmt.Errorf("plugins: list submissions to check: %w", err)
	}

	_ = rows.Close()

	var checkErrors []error

	for _, id := range ids {
		if err = s.checkSubmission(ctx, id); err != nil {
			s.log.Warn("plugins: check a submission", "submission_id", id, "err", err)

			checkErrors = append(checkErrors, err)
		}
	}

	return errors.Join(checkErrors...)
}

func (s *Service) checkSubmission(ctx context.Context, id int64) error {
	result, err := s.db.DB().ExecContext(ctx,
		`UPDATE plugin_submissions SET check_state = 'checking'
		WHERE id = ? AND outcome IS NULL AND check_state IN ('', 'checking')
			AND job_id IN (SELECT id FROM build_jobs WHERE state = 'succeeded')`,
		id,
	)
	if err != nil {
		return fmt.Errorf("plugins: start a submission check: %w", err)
	}

	changed, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("plugins: start a submission check: %w", err)
	}

	if changed == 0 {
		return nil
	}

	var sub checkedSubmission
	var finished sql.NullInt64

	if err = s.db.DB().QueryRowContext(ctx,
		`SELECT s.id, s.account_id, COALESCE(s.registration_id, 0), s.job_id, s.lang, s.plugin_name, s.source_url,
			s.folder, s.license, s.tag, j.commit_sha, j.plugin_name, j.plugin_version, j.finished_at
		FROM plugin_submissions s JOIN build_jobs j ON j.id = s.job_id WHERE s.id = ?`,
		id,
	).Scan(&sub.id, &sub.account, &sub.plugin, &sub.job, &sub.lang, &sub.name, &sub.source, &sub.folder, &sub.license,
		&sub.tag, &sub.commit, &sub.builtFor, &sub.version, &finished); err != nil {
		return fmt.Errorf("plugins: read a submission for checking: %w", err)
	}

	if !finished.Valid {
		return errors.New("plugins: a succeeded submission has no finish time")
	}

	finishedAt := time.UnixMicro(finished.Int64).UTC()

	if s.clock.Now().Sub(finishedAt) >= checkTimeout {
		problem := checkProblem{code: jobs.CodeCheckError, err: errors.New("archive check exceeded one hour")}

		s.log.Warn("plugins: archive check timed out", "submission_id", sub.id, "code", problem.code, "err", problem)

		return s.failCheck(ctx, sub, problem.code)
	}

	checked, checkErr := s.validateSubmission(ctx, sub)

	if checkErr != nil {
		var problem checkProblem

		if !errors.As(checkErr, &problem) {
			return fmt.Errorf("plugins: check a submission: %w", checkErr)
		}

		s.log.Warn("plugins: archive check refused a submission", "submission_id", sub.id, "code", problem.code, "err", checkErr)

		return s.failCheck(ctx, sub, problem.code)
	}

	if err = s.jobs.KeepCheckedArchives(ctx, sub.job, checked.archives); err != nil {
		return fmt.Errorf("plugins: keep checked archives: %w", err)
	}

	_, err = s.db.DB().ExecContext(ctx,
		`UPDATE plugin_submissions SET check_state = 'waiting-review', check_version = ?, check_level = ?
		WHERE id = ? AND outcome IS NULL AND check_state = 'checking'`,
		checked.version.Version,
		checked.version.Mndw,
		sub.id,
	)
	if err != nil {
		return fmt.Errorf("plugins: finish a submission check: %w", err)
	}

	return nil
}

func (s *Service) validateSubmission(ctx context.Context, sub checkedSubmission) (checkedResult, error) {
	entryFile, err := s.jobs.Open(ctx, sub.job, jobs.FileEntry)
	if errors.Is(err, jobs.ErrNotFound) {
		return checkedResult{}, checkProblem{code: jobs.CodeCheckError, err: errors.New("the successful job has no entry.json")}
	}

	if err != nil {
		return checkedResult{}, fmt.Errorf("plugins: open the entry of a submission: %w", err)
	}

	entry, err := io.ReadAll(io.LimitReader(entryFile, jobs.MaxEntryBytes+1))
	closeErr := entryFile.Close()

	if err == nil {
		err = closeErr
	}

	if err != nil {
		return checkedResult{}, fmt.Errorf("plugins: read the entry of a submission: %w", err)
	}

	if len(entry) == 0 || len(entry) > jobs.MaxEntryBytes {
		return checkedResult{}, checkProblem{code: jobs.CodeCheckError, err: errors.New("entry.json is empty or over its size limit")}
	}

	version, err := parseVersionEntry(entry, sub)
	if err != nil {
		return checkedResult{}, checkProblem{code: jobs.CodeCheckInvalid, err: err}
	}

	if len(version.Version) > maxCheckedVersion || len(version.Mndw) > maxCheckedLevel {
		return checkedResult{}, checkProblem{code: jobs.CodeCheckInvalid, err: errors.New("version or mndw level exceeds its storage limit")}
	}

	if compareLevels(version.Mndw, buildImageLevel) > 0 {
		return checkedResult{}, checkProblem{code: jobs.CodeCheckInvalid, err: fmt.Errorf("mndw level %s is newer than build image level %s", version.Mndw, buildImageLevel)}
	}

	name, ok := manifestName(version.Manifest)

	if !ok || name != sub.name || sub.builtFor != sub.name {
		return checkedResult{}, checkProblem{code: jobs.CodeCheckNameMismatch}
	}

	if version.Version != sub.version {
		return checkedResult{}, checkProblem{code: jobs.CodeCheckArchiveInvalid, err: errors.New("entry version differs from the version read from the source")}
	}

	stored, err := s.jobs.Archives(ctx, sub.job)
	if err != nil {
		return checkedResult{}, fmt.Errorf("plugins: list archives for checking: %w", err)
	}

	if !targetsMatch(stored, version.Archives) {
		return checkedResult{}, checkProblem{code: jobs.CodeCheckArchiveInvalid, err: errors.New("entry targets differ from the stored archives")}
	}

	checked := checkedResult{version: version, archives: make([]jobs.CheckedArchive, 0, len(stored))}

	for _, archive := range stored {
		file, openErr := s.jobs.Open(ctx, sub.job, jobs.ArchiveFile(archive.Target))

		if errors.Is(openErr, jobs.ErrNotFound) {
			return checkedResult{}, checkProblem{code: jobs.CodeCheckError, err: fmt.Errorf("stored archive %q is missing", archive.Target)}
		}

		if openErr != nil {
			return checkedResult{}, fmt.Errorf("plugins: open an archive for checking: %w", openErr)
		}

		data, readErr := io.ReadAll(io.LimitReader(file, jobs.MaxArchiveBytes+1))
		closeArchiveErr := file.Close()

		if readErr == nil {
			readErr = closeArchiveErr
		}

		if readErr != nil {
			return checkedResult{}, fmt.Errorf("plugins: read an archive for checking: %w", readErr)
		}

		if len(data) == 0 || len(data) > jobs.MaxArchiveBytes {
			return checkedResult{}, checkProblem{code: jobs.CodeCheckError, err: fmt.Errorf("stored archive %q is empty or over its size limit", archive.Target)}
		}

		target := archive.Target

		if target == "" {
			target = "any"
		}

		declaration := version.Archives[target]

		if err = repository.VerifyArchiveBytes(data, declaration); err != nil {
			return checkedResult{}, checkProblem{code: jobs.CodeCheckError, err: fmt.Errorf("verify stored archive %q: %w", archive.Target, err)}
		}

		if err = repository.CheckArchive(data, version, sub.name, version.Version); err != nil {
			return checkedResult{}, checkProblem{code: jobs.CodeCheckArchiveInvalid, err: fmt.Errorf("check archive %q: %w", archive.Target, err)}
		}

		checked.archives = append(checked.archives, jobs.CheckedArchive{Target: archive.Target, Bytes: data})
	}

	if moved, moveErr := s.tagMoved(ctx, sub); moveErr != nil {
		return checkedResult{}, moveErr
	} else if moved {
		return checkedResult{}, checkProblem{code: jobs.CodeCheckTagMoved}
	}

	if newer, versionErr := s.versionIsNew(ctx, sub.name, version); versionErr != nil {
		return checkedResult{}, versionErr
	} else if !newer {
		return checkedResult{}, checkProblem{code: jobs.CodeCheckVersionNotNew}
	}

	return checked, nil
}

func parseVersionEntry(raw []byte, sub checkedSubmission) (repository.Version, error) {
	// Decoding into a map keeps the last of a repeated key, so what the page shows and what is built from the entry
	// could differ from what the author wrote first.
	if err := jsondoc.Check(raw); err != nil {
		return repository.Version{}, fmt.Errorf("entry is not valid JSON: %w", err)
	}

	fields := map[string]json.RawMessage{}

	if err := json.Unmarshal(raw, &fields); err != nil || len(fields) == 0 {
		return repository.Version{}, errors.New("entry is not a JSON object")
	}

	archiveFields := map[string]json.RawMessage{}

	if err := json.Unmarshal(fields["archives"], &archiveFields); err != nil || len(archiveFields) == 0 {
		return repository.Version{}, errors.New("entry archives are not an object")
	}

	published, _ := json.Marshal("2000-01-01T00:00:00Z")
	commit, _ := json.Marshal(sub.commit)
	fields["publishedAt"] = published
	fields["sourceCommit"] = commit

	rawVersion, err := json.Marshal(fields)
	if err != nil {
		return repository.Version{}, fmt.Errorf("encode a version for the repository parser: %w", err)
	}

	index := map[string]any{
		"formatVersion": 1,
		"repository":    map[string]string{"name": "mndw", "homepage": "https://example.invalid/"},
		"serial":        1,
		"generatedAt":   "2000-01-01T00:00:00Z",
		"expiresAt":     "2001-01-01T00:00:00Z",
		"revokedKeys":   []string{},
		"plugins": []any{map[string]any{
			"name":     sub.name,
			"author":   map[string]string{"id": "mndw", "name": "mndw"},
			"source":   sub.source,
			"license":  sub.license,
			"versions": []json.RawMessage{rawVersion},
		}},
	}

	data, err := json.Marshal(index)
	if err != nil {
		return repository.Version{}, fmt.Errorf("encode an entry for the repository parser: %w", err)
	}

	parsed, err := repository.ParseIndex(data)
	if err != nil {
		return repository.Version{}, err
	}

	if len(parsed.Plugins) != 1 || len(parsed.Plugins[0].Versions) != 1 {
		return repository.Version{}, errors.New("entry has an unexpected number of versions")
	}

	version := parsed.Plugins[0].Versions[0]

	// ParseIndex skips unknown archive targets, so their raw count must match the parsed declarations.
	if len(archiveFields) != len(version.Archives) {
		return repository.Version{}, errors.New("entry has an unknown archive target")
	}

	version.Name = parsed.Plugins[0].Name

	return version, nil
}

func manifestName(raw json.RawMessage) (string, bool) {
	fields := map[string]json.RawMessage{}

	if json.Unmarshal(raw, &fields) != nil {
		return "", false
	}

	var name string

	if json.Unmarshal(fields["name"], &name) != nil {
		return "", false
	}

	return name, true
}

func targetsMatch(stored []jobs.Archive, declared map[string]repository.Archive) bool {
	if len(stored) != len(declared) {
		return false
	}

	for _, archive := range stored {
		target := archive.Target

		if target == "" {
			target = "any"
		}

		if _, ok := declared[target]; !ok {
			return false
		}
	}

	return true
}

func (s *Service) tagMoved(ctx context.Context, sub checkedSubmission) (bool, error) {
	var previous string
	err := s.db.DB().QueryRowContext(ctx,
		`SELECT j.commit_sha FROM plugin_submissions s JOIN build_jobs j ON j.id = s.job_id
		WHERE s.id != ? AND s.plugin_name = ? AND s.source_url = ? AND s.folder = ? AND s.tag = ?
			AND s.check_state IN ('waiting-review', 'approved', 'rejected') AND j.commit_sha != ? LIMIT 1`,
		sub.id,
		sub.name,
		sub.source,
		sub.folder,
		sub.tag,
		sub.commit,
	).Scan(&previous)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("plugins: check an earlier build of the tag: %w", err)
	}

	return previous != sub.commit, nil
}

func (s *Service) versionIsNew(ctx context.Context, name string, version repository.Version) (bool, error) {
	rows, err := s.db.DB().QueryContext(ctx,
		`SELECT check_version FROM plugin_submissions
		WHERE plugin_name = ? AND check_level = ?
			AND (check_state = 'approved' OR (check_state = 'waiting-review' AND outcome IS NULL))`,
		name,
		version.Mndw,
	)
	if err != nil {
		return false, fmt.Errorf("plugins: read earlier versions at this level: %w", err)
	}

	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var previous string

		if err = rows.Scan(&previous); err != nil {
			return false, fmt.Errorf("plugins: read an earlier version at this level: %w", err)
		}

		if compareVersions(version.Version, previous) <= 0 {
			return false, nil
		}
	}

	if err = rows.Err(); err != nil {
		return false, fmt.Errorf("plugins: read earlier versions at this level: %w", err)
	}

	return true, nil
}

func compareVersions(left, right string) int {
	left = strings.SplitN(left, "+", 2)[0]
	right = strings.SplitN(right, "+", 2)[0]
	leftCore, leftPre, _ := strings.Cut(left, "-")
	rightCore, rightPre, _ := strings.Cut(right, "-")
	leftParts := strings.Split(leftCore, ".")
	rightParts := strings.Split(rightCore, ".")

	for i := range 3 {
		if cmp := compareNumeric(leftParts[i], rightParts[i]); cmp != 0 {
			return cmp
		}
	}

	if leftPre == "" || rightPre == "" {
		if leftPre == rightPre {
			return 0
		}

		if leftPre == "" {
			return 1
		}

		return -1
	}

	leftIDs := strings.Split(leftPre, ".")
	rightIDs := strings.Split(rightPre, ".")

	for i := 0; i < min(len(leftIDs), len(rightIDs)); i++ {
		leftNumeric := digitsOnly(leftIDs[i])
		rightNumeric := digitsOnly(rightIDs[i])

		if leftNumeric && rightNumeric {
			if cmp := compareNumeric(leftIDs[i], rightIDs[i]); cmp != 0 {
				return cmp
			}
		} else if leftNumeric != rightNumeric {
			if leftNumeric {
				return -1
			}

			return 1
		} else if cmp := strings.Compare(leftIDs[i], rightIDs[i]); cmp != 0 {
			return cmp
		}
	}

	if len(leftIDs) < len(rightIDs) {
		return -1
	}

	if len(leftIDs) > len(rightIDs) {
		return 1
	}

	return 0
}

func compareNumeric(left, right string) int {
	if len(left) != len(right) {
		if len(left) < len(right) {
			return -1
		}

		return 1
	}

	return strings.Compare(left, right)
}

func digitsOnly(value string) bool {
	for i := range len(value) {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}

	return true
}

func compareLevels(left, right string) int {
	leftParts := strings.Split(left, ".")
	rightParts := strings.Split(right, ".")

	for i := 0; i < max(len(leftParts), len(rightParts)); i++ {
		leftPart := "0"
		rightPart := "0"

		if i < len(leftParts) {
			leftPart = leftParts[i]
		}

		if i < len(rightParts) {
			rightPart = rightParts[i]
		}

		if cmp := compareNumeric(leftPart, rightPart); cmp != 0 {
			return cmp
		}
	}

	return 0
}

func (s *Service) failCheck(ctx context.Context, sub checkedSubmission, code jobs.Code) error {
	var failed ended
	err := s.db.DB().QueryRowContext(ctx,
		`UPDATE plugin_submissions SET outcome = ?, closed_at = ?, check_state = ?, check_code = ?
		WHERE id = ? AND outcome IS NULL AND check_state = 'checking'
		RETURNING id, account_id, COALESCE(registration_id, 0), lang, plugin_name, tag, outcome`,
		outcomeFailed,
		s.clock.Now().UTC().UnixMicro(),
		checkFailed,
		string(code),
		sub.id,
	).Scan(&failed.ID, &failed.AccountID, &failed.PluginID, &failed.Lang, &failed.Name, &failed.Tag, &failed.Outcome)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("plugins: close a failed check: %w", err)
	}

	failed.Code = code

	s.sendEnded(ctx, []ended{failed})

	return nil
}

func checkCode(code jobs.Code) bool {
	return strings.HasPrefix(string(code), "check-")
}
