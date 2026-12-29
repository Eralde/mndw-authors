package review

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/eralde/mndw-authors/internal/jobs"
	"github.com/eralde/mndw-authors/internal/plugins"
	"github.com/eralde/mndw-authors/internal/web"
	"github.com/eralde/mndw/daemon/contracts-go/jsondoc"
	"github.com/eralde/mndw/daemon/contracts-go/manifest"
)

const (
	// The part of a log the page shows: its end, where a failed build says why. The whole log is a download.
	maxShownLines = 1000
	maxShownBytes = 64 << 10
	maxShownLine  = 300
	// maxChanges is how many lines that raise nothing the table keeps. A line that raises rights is never dropped.
	maxChanges = 200
	// maxValue cuts a value of the table. The manifest in an archive may be 1 MiB; a value over this is cut and a
	// highlighted line that is cut says so in a red box.
	maxValue = 2000
	// downloadTime is how long a file may take to go out; the largest snapshot is 32 MiB.
	downloadTime = 15 * time.Minute
)

type sizeText struct {
	Value string
	Big   bool
}

func sizeOf(n int64) sizeText {
	if n >= 1<<20 {
		return sizeText{Value: fmt.Sprintf("%.1f", float64(n)/(1<<20)), Big: true}
	}

	// A file with something in it never reads 0.0.
	return sizeText{Value: fmt.Sprintf("%.1f", max(float64(n)/1024, 0.1*float64(min(n, 1))))}
}

type archiveView struct {
	Target string
	File   string
	Size   sizeText
	SHA256 string
}

// fileView is a download: Name is the last part of its address, Key the text that names it.
type fileView struct {
	Name string
	Key  string
	Size sizeText
	Cut  bool
	// Empty is a difference file with nothing in it: there is nothing to download.
	Empty bool
}

// mark is a red box: what is different from the version this one is compared with. WasKey and NowKey name the two values.
type mark struct {
	Key, WasKey, NowKey string
	Prev, Cur           string
}

func newMark(key, prev, cur string) mark {
	return mark{Key: key, WasKey: "review.was", NowKey: "review.now", Prev: prev, Cur: cur}
}

// withWas names the older value of a mark with a key of its own, for a version that is no longer approved.
func withWas(m mark, key string) mark {
	m.WasKey = key

	return m
}

type pageData struct {
	Status         string
	ID             int64
	Since          string
	Wait           age
	Plugin         string
	Version        string
	Level          string
	Tag            string
	Author         string
	Source         string
	Commit         string
	CommitLink     string
	Folder         string
	License        string
	Marks          []mark
	First          bool
	PrevVersion    string
	PrevLevel      string
	HasBackend     bool
	ValuesCut      bool
	Diffed         bool
	ManifestFailed bool
	PrevFailed     bool
	Changes        []row
	MoreChanges    int
	Raising        int
	Parts          []part
	Archives       []archiveView
	Files          []fileView
	Log            string
	LogCut         bool
	LogShownCut    bool
	// AuthorBlocked says that the author's account is blocked: the version cannot be approved. RejectedBefore is the
	// last rejection of this plugin after its last approved version, if there is one.
	AuthorBlocked  bool
	RejectedBefore *rejectedBefore
	// CodeChangesCut says that a file of code changes was cut to keep.
	CodeChangesCut bool
	// NoticeChar is the character a refused reason holds that cannot be seen, and NoticeLine its line.
	NoticeChar string
	NoticeLine int
	// Hash is the archives' hash and Commit the build's commit: the forms of a waiting version carry both back.
	Hash string
	// Notice is the key of the red box that says a press decided nothing. TypedReason is a refused reason, given back.
	Notice      string
	TypedReason string
	// NoCompare says that the first version was built before any version was approved, and one is approved now.
	NoCompare bool
	// Withdrawn says that the version compared with is no longer approved.
	Withdrawn bool
	// The decision of a version nobody waits for any more.
	Decision      string
	DecidedBy     string
	DecidedAt     string
	DecidedReason string
}

// rejectedBefore is what a rejected version of the same plugin said, for the review of the next one.
type rejectedBefore struct {
	Version string
	At      string
	Reason  string
}

// CanApprove says whether the page offers an approval: nobody has seen what a version asks for when its manifest cannot
// be read, and the version of a blocked author goes no further.
func (d pageData) CanApprove() bool {
	return !d.ManifestFailed && !d.AuthorBlocked
}

// AnyBox says whether the page shows a red box of any kind.
func (d pageData) AnyBox() bool {
	return len(d.Marks) > 0 || d.ManifestFailed || d.PrevFailed || d.ValuesCut || d.AuthorBlocked || d.RejectedBefore != nil
}

// row is a line of the table: a change, or, for packages, all the names of one kind of change.
type row struct {
	Change

	Names []string
}

// part is a count of highlighted lines in one place of the manifest.
type part struct {
	Key string
	N   int
}

func authorLabel(name, id string) string {
	return visible(name, maxName) + " (" + visible(id, maxName) + ")"
}

func (s *Service) getPage(w http.ResponseWriter, r *http.Request) {
	id, ok := submissionID(w, r)

	if !ok {
		return
	}

	s.showPage(w, r, id, http.StatusOK, reasonFine, "")
}

// submissionID reads the number in the path; a bad one answers not found.
func submissionID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		web.Error(w, r, http.StatusNotFound)

		return 0, false
	}

	return id, true
}

// readPage reads a submission and what its page shows. A missing one answers not found and a failure the plain error
// page; both mean the caller returns.
func (s *Service) readPage(w http.ResponseWriter, r *http.Request, id int64) (record, pageData, bool) {
	rec, err := s.load(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) {
		web.Error(w, r, http.StatusNotFound)

		return record{}, pageData{}, false
	}

	if err != nil {
		s.fail(w, r, "read a submission", err)

		return record{}, pageData{}, false
	}

	data := pageData{
		Status:     rec.status(),
		ID:         rec.id,
		Plugin:     visible(rec.plugin, maxName),
		Version:    visible(rec.version, maxName),
		Tag:        visible(rec.tag, maxName),
		Author:     authorLabel(rec.authorName, rec.authorID),
		Commit:     visible(rec.commit, 40),
		CommitLink: plugins.CommitLink(rec.source, rec.commit),
	}

	switch data.Status {
	case statusWaiting:
		if data, err = s.fill(r.Context(), rec); err != nil {
			s.fail(w, r, "read a submission to review", err)

			return record{}, pageData{}, false
		}
	case statusDecided:
		data.Decision, data.DecidedReason = outcomeApproved, rec.reason

		if rec.outcome == outcomeRejected || rec.checkState == outcomeRejected {
			data.Decision = outcomeRejected
		}

		if rec.deciderID != "" {
			data.DecidedBy, data.DecidedAt = authorLabel(rec.deciderName, rec.deciderID), rec.decidedAt.Format("2006-01-02 15:04 UTC")
		}
	}

	return rec, data, true
}

// showPage writes the page of a submission with a status; a refused press shows its notice and the reason that was
// typed above the page it is about.
func (s *Service) showPage(w http.ResponseWriter, r *http.Request, id int64, status int, notice reasonProblem, reason string) {
	_, data, ok := s.readPage(w, r, id)

	if !ok {
		return
	}

	data.Notice, data.TypedReason = notice.Key, reason

	if notice.Char != 0 {
		data.NoticeChar, data.NoticeLine = fmt.Sprintf("[U+%04X]", notice.Char), notice.Line
	}

	s.site.Render(w, r, status, web.View{Name: "admin-submission", TitleKey: "review.page_title", Data: data})
}

// fill gathers everything the page of a waiting submission shows. A file that cannot be read never fails the page: it
// shows that it could not be read.
func (s *Service) fill(ctx context.Context, rec record) (pageData, error) {
	job, err := s.jobs.Get(ctx, rec.jobID)
	if err != nil {
		return pageData{}, err
	}

	data := pageData{
		Status:     statusWaiting,
		ID:         rec.id,
		Since:      rec.since.Format("2006-01-02 15:04 UTC"),
		Wait:       ageOf(s.clock.Now().Sub(rec.since)),
		Plugin:     visible(rec.plugin, maxName),
		Version:    visible(rec.version, maxName),
		Level:      visible(rec.level, maxName),
		Tag:        visible(rec.tag, maxName),
		Author:     authorLabel(rec.authorName, rec.authorID),
		Source:     visible(rec.source, maxText),
		Commit:     visible(job.Commit, 40),
		CommitLink: plugins.CommitLink(rec.source, job.Commit),
		Folder:     visible(rec.folder, maxText),
		Diffed:     job.Diffed,
		License:    visible(rec.license, maxName),

		AuthorBlocked: rec.authorBlocked,
	}

	prev, before, err := s.compare(ctx, rec, job, &data)
	if err != nil {
		return pageData{}, err
	}

	after, err := s.manifestOf(ctx, rec.jobID)
	if err != nil {
		s.log.Warn("review: the manifest of a submission cannot be read", "submission", rec.id, "err", err)

		data.ManifestFailed = true
	}

	var changes []Change

	// Comparing with a version that could not be read would show everything as new: say so and show it all.
	if after != nil {
		data.HasBackend = after.Backend.Kind != ""
		changes = Diff(before, after)
	}

	if prev != nil && prev.license != rec.license {
		changes = append(changes, Change{Area: AreaPlugin, Kind: KindChanged, Field: "license", From: prev.license, To: rec.license})
	}

	data.Changes = s.tidy(&data, changes)

	if data.Archives, err = s.archives(ctx, rec.jobID); err != nil {
		return pageData{}, err
	}

	if data.Hash, err = archivesHash(ctx, s.db.DB(), rec.jobID); err != nil {
		return pageData{}, err
	}

	data.Files = files(job)

	for _, f := range data.Files {
		data.CodeChangesCut = data.CodeChangesCut || f.Cut && (f.Name == "patch" || f.Name == "lockfiles")
	}

	if data.RejectedBefore, err = s.rejectedBefore(ctx, rec); err != nil {
		return pageData{}, err
	}

	if data.Log, data.LogCut, data.LogShownCut, err = s.logOf(ctx, job); err != nil {
		return pageData{}, err
	}

	return data, nil
}

// rejectedBefore finds the last rejection of this plugin after its last approved version before this one. An author
// may send the same tag and commit again, and a second administrator should read why the first refused it.
func (s *Service) rejectedBefore(ctx context.Context, rec record) (*rejectedBefore, error) {
	var (
		version, reason string
		closed          int64
	)

	err := s.db.DB().QueryRowContext(
		ctx,
		`SELECT check_version, decision_reason, COALESCE(closed_at, 0) FROM plugin_submissions
		WHERE registration_id = ? AND check_state = 'rejected' AND id < ?
			AND id > COALESCE((SELECT MAX(id) FROM plugin_submissions
				WHERE registration_id = ? AND check_state = 'approved' AND id < ?), 0)
		ORDER BY id DESC LIMIT 1`,
		rec.registrationID,
		rec.id,
		rec.registrationID,
		rec.id,
	).Scan(&version, &reason, &closed)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}

	if err != nil {
		return nil, err
	}

	return &rejectedBefore{
		Version: visible(version, maxName),
		At:      time.UnixMicro(closed).UTC().Format("2006-01-02 15:04 UTC"),
		// The reason was checked when it was stored, and its line ends are part of it.
		Reason: reason,
	}, nil
}

// compare finds what the version is compared with: the approved version its code changes were made against (the
// previous job of its build). Both the red marks and the table use it, so they agree with the code changes. A newer
// approved version is a red mark of its own. It returns the compared record and its manifest; either may be nil.
func (s *Service) compare(ctx context.Context, rec record, job jobs.Job, data *pageData) (*record, *manifest.Manifest, error) {
	newest, hasNewest, err := s.lastApproved(ctx, rec)
	if err != nil {
		return nil, nil, err
	}

	var prev *record

	if job.PreviousJobID == 0 {
		data.First, data.NoCompare = true, hasNewest
	} else {
		found, loadErr := s.loadByJob(ctx, job.PreviousJobID)

		switch {
		case errors.Is(loadErr, sql.ErrNoRows):
			data.PrevFailed = true
		case loadErr != nil:
			return nil, nil, loadErr
		default:
			prev = &found
		}
	}

	// A version approved after this one was built, when the code changes were made against an older one or against none.
	// The newest approved version is never older than the one compared with, unless that one is no longer approved.
	if hasNewest && (prev == nil || newest.id > prev.id) {
		box := newMark("newer", "", visible(newest.version, maxName))
		box.NowKey = "review.newest"

		switch {
		case prev != nil:
			box.Prev, box.WasKey = visible(prev.version, maxName), "review.compared"
		case data.First:
			box.Key = "newer_first"
		}

		data.Marks = append(data.Marks, box)
	}

	if prev == nil {
		return nil, nil, nil
	}

	data.PrevVersion, data.PrevLevel = visible(prev.version, maxName), visible(prev.level, maxName)

	was := "review.was"

	if prev.checkState != "approved" {
		data.Withdrawn, was = true, "review.compared"

		data.Marks = append(data.Marks, withWas(newMark("withdrawn", data.PrevVersion, ""), was))
	}

	if prev.source != rec.source {
		data.Marks = append(data.Marks, withWas(newMark("source", visible(prev.source, maxText), data.Source), was))
	}

	if prev.accountID != rec.accountID {
		data.Marks = append(data.Marks, withWas(newMark("author", authorLabel(prev.authorName, prev.authorID), data.Author), was))
	}

	if prev.folder != rec.folder {
		data.Marks = append(data.Marks, withWas(newMark("folder", visible(prev.folder, maxText), data.Folder), was))
	}

	before, err := s.manifestOf(ctx, prev.jobID)
	if err != nil {
		s.log.Warn("review: the manifest of the compared version cannot be read", "submission", prev.id, "err", err)

		data.PrevFailed = true
	}

	return prev, before, nil
}

// partOrder is the order of the count above the table: open routes first, because they are the most serious.
var partOrder = []string{"open", "capability", "backend", "package", "service", "route"}

// groupPackages puts all packages added, and all removed, in one row each, so that a long list is not a long table.
// The row stands where the first package of its kind stood.
func groupPackages(changes []Change) []row {
	out := make([]row, 0, len(changes))
	at := map[Kind]int{}

	for _, c := range changes {
		if c.Area != AreaPackage {
			out = append(out, row{Change: c})

			continue
		}

		i, ok := at[c.Kind]

		if !ok {
			at[c.Kind] = len(out)
			name := c.Name
			c.Name = ""
			out = append(out, row{Change: c, Names: []string{name}})

			continue
		}

		out[i].Names = append(out[i].Names, c.Name)
	}

	return out
}

// tidy counts what raises rights, drops lines that raise nothing beyond maxChanges, and makes every value safe to show.
// A line that raises rights is never dropped, and no package name is cut away; when another value of a highlighted
// line is cut, the page says so.
func (s *Service) tidy(data *pageData, changes []Change) []row {
	kept := make([]row, 0, len(changes))
	counts := map[string]int{}
	plain := 0

	for _, c := range groupPackages(changes) {
		if !c.Raises {
			if plain++; plain > maxChanges {
				data.MoreChanges++

				continue
			}
		} else {
			lines := max(len(c.Names), 1)
			data.Raising += lines

			if c.Open {
				counts["open"] += lines
			} else {
				counts[string(c.Area)] += lines
			}
		}

		for _, text := range append([]string{c.Name, c.Field, c.From, c.To}, c.Names...) {
			data.ValuesCut = data.ValuesCut || (c.Raises && utf8.RuneCountInString(text) > maxValue)
		}

		c.Name, c.Field, c.From, c.To = visible(c.Name, maxValue), visible(c.Field, maxValue), visible(c.From, maxValue), visible(c.To, maxValue)

		for i, name := range c.Names {
			c.Names[i] = visible(name, maxValue)
		}

		kept = append(kept, c)
	}

	for _, key := range partOrder {
		if counts[key] > 0 {
			data.Parts = append(data.Parts, part{Key: "review.part_" + key, N: counts[key]})
		}
	}

	return kept
}

func (s *Service) archives(ctx context.Context, jobID int64) ([]archiveView, error) {
	stored, err := s.jobs.Archives(ctx, jobID)
	if err != nil {
		return nil, err
	}

	out := make([]archiveView, 0, len(stored))

	for _, a := range stored {
		out = append(out, archiveView{Target: a.Target, File: archiveName(a.Target), Size: sizeOf(a.Size), SHA256: visible(a.SHA256, 64)})
	}

	return out, nil
}

func archiveName(target string) string {
	if target == "" {
		return "archive"
	}

	return "archive-" + target
}

func files(job jobs.Job) []fileView {
	var out []fileView

	if job.Diffed {
		out = append(out,
			fileView{Name: "patch", Key: "review.file_patch", Size: sizeOf(job.PatchSize), Cut: job.PatchTruncated, Empty: job.PatchSize == 0},
			fileView{Name: "lockfiles", Key: "review.file_lockfiles", Size: sizeOf(job.LockSize), Cut: job.LockTruncated, Empty: job.LockSize == 0},
		)
	}

	out = append(out,
		fileView{Name: "snapshot", Key: "review.file_snapshot", Size: sizeOf(job.SnapshotSize)},
		fileView{Name: "log", Key: "review.file_log", Size: sizeOf(job.LogSize), Cut: job.LogTruncated},
	)

	return out
}

// manifestOf reads the manifest of the entry a build left, with the validator the repository uses.
func (s *Service) manifestOf(ctx context.Context, jobID int64) (*manifest.Manifest, error) {
	f, err := s.jobs.Open(ctx, jobID, jobs.FileEntry)
	if err != nil {
		return nil, err
	}

	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(io.LimitReader(f, jobs.MaxEntryBytes+1))
	if err != nil {
		return nil, err
	}

	if len(raw) > jobs.MaxEntryBytes {
		return nil, errors.New("the entry is over its size limit")
	}

	// A struct would also match "Manifest" and "MANIFEST"; the archive check and the repository's parser read the
	// exact key "manifest", and the page must show what they built and checked.
	if err = jsondoc.Check(raw); err != nil {
		return nil, errors.New("the entry is not valid JSON")
	}

	fields := map[string]json.RawMessage{}

	if err = json.Unmarshal(raw, &fields); err != nil {
		return nil, errors.New("the entry is not JSON")
	}

	m, err := manifest.Validate(fields["manifest"])
	if err != nil {
		// The validator's words hold the author's text: the log gets the plain fact.
		return nil, errors.New("the manifest is not valid")
	}

	return m, nil
}

// logOf reads the end of the build log. The service cleaned it when it stored it and it is cleaned again here, so a
// file that was changed on disk cannot bring a control or direction character to the page. Each line is shown behind a
// number the page itself writes, so no line of the log can pass for the page's own words.
func (s *Service) logOf(ctx context.Context, job jobs.Job) (string, bool, bool, error) {
	f, err := s.jobs.Open(ctx, job.ID, jobs.FileLog)
	if errors.Is(err, jobs.ErrNotFound) {
		return "", job.LogTruncated, false, nil
	}

	if err != nil {
		return "", false, false, err
	}

	defer func() { _ = f.Close() }()

	raw, err := io.ReadAll(io.LimitReader(f, s.jobs.Limits().LogBytes))
	if err != nil {
		return "", false, false, err
	}

	text, cut := tailLines(jobs.CleanText(string(raw)))

	return text, job.LogTruncated, cut, nil
}

// controlPictures turns the pictures the service stored for control characters back into the [U+XXXX] the page promises.
var controlPictures = func() *strings.Replacer {
	pairs := make([]string, 0, 68)

	for r := rune(0); r < 0x20; r++ {
		pairs = append(pairs, string(0x2400+r), fmt.Sprintf("[U+%04X]", r))
	}

	return strings.NewReplacer(append(pairs, "\u2421", "[U+007F]")...)
}()

// tailLines numbers the lines of a log and keeps its end. A line counts by what is shown of it, so one very long last
// line cannot push every other line out.
func tailLines(text string) (string, bool) {
	if text == "" {
		return "", false
	}

	lines := strings.Split(strings.TrimSuffix(text, "\n"), "\n")
	first, cut, size := 0, false, 0

	for i := len(lines) - 1; i >= 0; i-- {
		if size += min(utf8.RuneCountInString(lines[i]), maxShownLine) + 1; size > maxShownBytes || len(lines)-i > maxShownLines {
			first, cut = i+1, true

			break
		}
	}

	var out strings.Builder

	for i, line := range lines[first:] {
		cut = cut || utf8.RuneCountInString(line) > maxShownLine

		fmt.Fprintf(&out, "%5d │ %s\n", first+i+1, visible(controlPictures.Replace(strings.ReplaceAll(line, "\t", "    ")), maxShownLine))
	}

	return out.String(), cut
}

// download is how a file leaves the service. The name of the file is made here, from the number of the submission and
// a word of this table; nothing the author or the request wrote is part of it.
type download struct {
	file jobs.File
	mime string
	ext  string
}

func downloadFor(name string) (download, bool) {
	text := "text/plain; charset=utf-8"

	switch name {
	case "patch":
		return download{jobs.FilePatch, text, "diff"}, true
	case "lockfiles":
		return download{jobs.FileLockDiff, text, "diff"}, true
	case "log":
		return download{jobs.FileLog, text, "txt"}, true
	case "snapshot":
		return download{jobs.FileSnapshot, "application/octet-stream", "tar"}, true
	case "archive":
		return download{jobs.ArchiveFile(""), "application/zip", "zip"}, true
	}

	if target, ok := strings.CutPrefix(name, "archive-"); ok && slices.Contains(jobs.ArchiveTargets, target) {
		return download{jobs.ArchiveFile(target), "application/zip", "zip"}, true
	}

	return download{}, false
}

func (s *Service) getFile(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	d, known := downloadFor(r.PathValue("name"))

	if err != nil || id <= 0 || !known {
		web.Error(w, r, http.StatusNotFound)

		return
	}

	rec, err := s.load(r.Context(), id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && rec.status() != statusWaiting) {
		web.Error(w, r, http.StatusNotFound)

		return
	}

	if err != nil {
		s.fail(w, r, "read a submission", err)

		return
	}

	f, err := s.jobs.Open(r.Context(), rec.jobID, d.file)
	if errors.Is(err, jobs.ErrNotFound) {
		web.Error(w, r, http.StatusNotFound)

		return
	}

	if err != nil {
		s.fail(w, r, "open a file of a submission", err)

		return
	}

	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		s.fail(w, r, "read a file of a submission", err)

		return
	}

	name := fmt.Sprintf("submission-%d-%s.%s", rec.id, r.PathValue("name"), d.ext)

	w.Header().Set("Content-Type", d.mime)
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))

	// A large snapshot on a slow line needs more than the server's write limit.
	if err = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(downloadTime)); err != nil && !errors.Is(err, http.ErrNotSupported) {
		s.log.Warn("review: no longer deadline for a download", "submission", rec.id, "err", err)
	}

	if _, err = io.Copy(w, f); err != nil {
		s.log.Warn("review: a download did not finish", "submission", rec.id, "file", r.PathValue("name"), "err", err)
	}
}
