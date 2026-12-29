package review

import (
	"cmp"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/eralde/mndw/daemon/contracts-go/manifest"
)

// Area says what part of a manifest a change is in. The page turns it into a heading from the catalog.
type Area string

const (
	AreaCapability Area = "capability"
	AreaBackend    Area = "backend"
	AreaPackage    Area = "package"
	AreaService    Area = "service"
	AreaRoute      Area = "route"
	AreaPlugin     Area = "plugin"
)

// Kind says whether something was added, removed or changed.
type Kind string

const (
	KindAdded   Kind = "added"
	KindRemoved Kind = "removed"
	KindChanged Kind = "changed"
)

// Change is one line of the table. Name, Field, From and To are the author's words and are shown as data. Raises marks
// what may give the plugin more rights than the version it is compared with had; Open marks a route that anybody can
// call without a session, or a change to one.
type Change struct {
	Area   Area
	Kind   Kind
	Name   string
	Field  string
	From   string
	To     string
	Raises bool
	Open   bool
}

// Diff lists what changed in the manifest from prev to cur, the lines that matter most first: those about an open
// route, then the other lines that raise rights, then the rest. With no prev (a first version) everything cur asks for
// is listed as added.
func Diff(prev, cur *manifest.Manifest) []Change {
	if prev == nil {
		// The frame is on unless the manifest turns it off, so only a plugin that turns it off is a change.
		prev = &manifest.Manifest{Frame: true}
	}

	var out []Change

	out = append(out, diffSet(AreaCapability, expandExec(prev.Capabilities), expandExec(cur.Capabilities), manifest.IsDeviceConditionCapability)...)
	out = append(out, diffBackend(prev.Backend, cur.Backend)...)
	out = append(out, diffSet(AreaPackage, prev.Backend.Packages, cur.Backend.Packages, nil)...)
	out = append(out, diffServices(prev.Backend.HostServices, cur.Backend.HostServices)...)
	out = append(out, diffRoutes(prev.Backend.Routes, cur.Backend.Routes)...)

	// What the user of the device sees and where a page lives give no rights; they are shown as plain lines.
	for _, f := range []struct{ field, from, to string }{
		{"type", string(prev.Type), string(cur.Type)},
		{"route", prev.Route, cur.Route},
		{"label", prev.Label, cur.Label},
		{"description", prev.Description, cur.Description},
		{"removalNote", prev.RemovalNote, cur.RemovalNote},
		{"entry", prev.Entry, cur.Entry},
		{"frame", strconv.FormatBool(prev.Frame), strconv.FormatBool(cur.Frame)},
	} {
		out = append(out, scalar(AreaPlugin, "", f.field, f.from, f.to, false)...)
	}

	slices.SortStableFunc(out, func(a, b Change) int { return cmp.Compare(rank(a), rank(b)) })

	return out
}

func rank(c Change) int {
	switch {
	case c.Open:
		return 0
	case c.Raises:
		return 1
	case c.Area == AreaPlugin:
		// What the user sees comes before the long lists of plain lines, so that it cannot fall out of the table.
		return 2
	}

	return 3
}

// expandExec gives every program of an "exec:a,b" capability a line of its own, so that one more program cannot hide
// in a long list.
func expandExec(capabilities []string) []string {
	var out []string

	for _, c := range capabilities {
		if programs, ok := strings.CutPrefix(c, "exec:"); ok {
			for _, program := range strings.Split(programs, ",") {
				out = append(out, "exec:"+program)
			}

			continue
		}

		out = append(out, c)
	}

	return out
}

// diffSet compares two lists as sets. An addition raises, except a condition (the backend starts only on a device that
// meets it): adding one narrows who gets the backend and removing one widens it.
func diffSet(area Area, prev, cur []string, condition func(string) bool) []Change {
	var out []Change

	isCondition := func(name string) bool { return condition != nil && condition(name) }

	for _, name := range slices.Sorted(maps.Keys(toSet(cur))) {
		if !slices.Contains(prev, name) {
			out = append(out, Change{Area: area, Kind: KindAdded, Name: name, Raises: !isCondition(name)})
		}
	}

	for _, name := range slices.Sorted(maps.Keys(toSet(prev))) {
		if !slices.Contains(cur, name) {
			out = append(out, Change{Area: area, Kind: KindRemoved, Name: name, Raises: isCondition(name)})
		}
	}

	return out
}

func toSet(list []string) map[string]struct{} {
	set := map[string]struct{}{}

	for _, item := range list {
		set[item] = struct{}{}
	}

	return set
}

// scalar compares one value. A value that is set or changed raises when raises says so; one that is cleared never does.
func scalar(area Area, name, field, from, to string, raises bool) []Change {
	switch {
	case from == to:
		return nil
	case from == "":
		return []Change{{Area: area, Kind: KindAdded, Name: name, Field: field, To: to, Raises: raises}}
	case to == "":
		return []Change{{Area: area, Kind: KindRemoved, Name: name, Field: field, From: from}}
	}

	return []Change{{Area: area, Kind: KindChanged, Name: name, Field: field, From: from, To: to, Raises: raises}}
}

// runtimeOf is the runtime a backend has: a service without one runs as a program of its own, without the plugin host.
func runtimeOf(b manifest.Backend) string {
	if b.Runtime == "" && b.Kind == manifest.BackendKindService {
		return string(manifest.BackendRuntimeNativeStandalone)
	}

	return b.Runtime
}

func number(n int64) string {
	if n == 0 {
		return ""
	}

	return strconv.FormatInt(n, 10)
}

func quoteList(list []string, separator string) string {
	quoted := make([]string, len(list))

	for i, item := range list {
		quoted[i] = strconv.Quote(item)
	}

	return strings.Join(quoted, separator)
}

func diffBackend(prev, cur manifest.Backend) []Change {
	var out []Change

	for _, f := range []struct {
		field, from, to string
		raises          bool
	}{
		{"kind", string(prev.Kind), string(cur.Kind), true},
		{"runtime", runtimeOf(prev), runtimeOf(cur), true},
		{"command", prev.Command, cur.Command, true},
		{"removeCommand", prev.RemoveCommand, cur.RemoveCommand, true},
		{"protocolVersion", number(int64(prev.ProtocolVersion)), number(int64(cur.ProtocolVersion)), false},
	} {
		out = append(out, scalar(AreaBackend, "", f.field, f.from, f.to, f.raises)...)
	}

	// An argument can be a limit, so every change of the list raises, a removal too; the list is compared as it is,
	// not as one line.
	if !slices.Equal(prev.Args, cur.Args) {
		out = append(out, Change{
			Area:   AreaBackend,
			Kind:   kindOf(len(prev.Args) == 0, len(cur.Args) == 0),
			Field:  "args",
			From:   quoteList(prev.Args, " "),
			To:     quoteList(cur.Args, " "),
			Raises: true,
		})
	}

	return out
}

func kindOf(noFrom, noTo bool) Kind {
	switch {
	case noFrom:
		return KindAdded
	case noTo:
		return KindRemoved
	}

	return KindChanged
}

// diffServices compares the mndw services the backend may call. A new service or a higher version raises.
func diffServices(prev, cur map[string]int) []Change {
	var out []Change

	for _, name := range slices.Sorted(maps.Keys(cur)) {
		before, had := prev[name]

		switch {
		case !had:
			out = append(out, Change{Area: AreaService, Kind: KindAdded, Name: name, To: strconv.Itoa(cur[name]), Raises: true})
		case before != cur[name]:
			out = append(out, Change{
				Area:   AreaService,
				Kind:   KindChanged,
				Name:   name,
				From:   strconv.Itoa(before),
				To:     strconv.Itoa(cur[name]),
				Raises: cur[name] > before,
			})
		}
	}

	for _, name := range slices.Sorted(maps.Keys(prev)) {
		if _, kept := cur[name]; !kept {
			out = append(out, Change{Area: AreaService, Kind: KindRemoved, Name: name, From: strconv.Itoa(prev[name])})
		}
	}

	return out
}

// routeField is one part of a route: raw is what is compared, shown is what the page prints, under the name the
// manifest gives the field.
type routeField struct {
	name, raw, shown string
}

// routeFields lists the parts of a route that decide who can call it and what runs, most important first. An absent
// access is a session; absent limits are left out.
func routeFields(r manifest.BackendRoute) []routeField {
	access := cmp.Or(r.Access, string(manifest.BackendAccessSession))

	fields := []routeField{
		{"access", access, strconv.Quote(access)},
		{"command", r.Command, strconv.Quote(r.Command)},
		{"transport", r.Transport, strconv.Quote(r.Transport)},
		{"method", r.Method, strconv.Quote(r.Method)},
		{"path", r.Path, strconv.Quote(r.Path)},
		{"protocols", strings.Join(r.Protocols, "\x00"), quoteList(r.Protocols, ", ")},
		{"maxBodyBytes", number(r.MaxBodyBytes), number(r.MaxBodyBytes)},
		{"maxMessageBytes", number(r.MaxMessageBytes), number(r.MaxMessageBytes)},
	}

	return slices.DeleteFunc(fields, func(f routeField) bool { return f.raw == "" })
}

func routeSummary(r manifest.BackendRoute) string {
	parts := []string{}

	for _, f := range routeFields(r) {
		parts = append(parts, f.name+"="+f.shown)
	}

	return strings.Join(parts, " ")
}

func isOpen(r manifest.BackendRoute) bool {
	return r.Access == string(manifest.BackendAccessPublic)
}

// diffRoutes pairs routes by their id. A new route raises. For a route that stays, each part that changed is a line of
// its own, and all of them raise except a part that is cleared or a limit that became smaller. Every line of an open
// route is marked open and comes first.
func diffRoutes(prev, cur []manifest.BackendRoute) []Change {
	before := map[string]manifest.BackendRoute{}

	for _, r := range prev {
		before[r.ID] = r
	}

	now := map[string]manifest.BackendRoute{}

	for _, r := range cur {
		now[r.ID] = r
	}

	var out []Change

	for _, id := range slices.Sorted(maps.Keys(now)) {
		r := now[id]
		old, had := before[id]

		if !had {
			out = append(out, Change{Area: AreaRoute, Kind: KindAdded, Name: id, To: routeSummary(r), Raises: true, Open: isOpen(r)})

			continue
		}

		out = append(out, diffRoute(id, old, r)...)
	}

	for _, id := range slices.Sorted(maps.Keys(before)) {
		if _, kept := now[id]; !kept {
			out = append(out, Change{Area: AreaRoute, Kind: KindRemoved, Name: id, From: routeSummary(before[id])})
		}
	}

	return out
}

func diffRoute(id string, old, cur manifest.BackendRoute) []Change {
	was := map[string]routeField{}

	for _, f := range routeFields(old) {
		was[f.name] = f
	}

	var out []Change

	for _, name := range []string{"access", "command", "transport", "method", "path", "protocols", "maxBodyBytes", "maxMessageBytes"} {
		after := routeField{name: name}

		for _, f := range routeFields(cur) {
			if f.name == name {
				after = f
			}
		}

		before := was[name]

		if before.raw == after.raw {
			continue
		}

		raises := after.raw != ""

		switch name {
		case "access":
			raises = after.raw == string(manifest.BackendAccessPublic)
		case "maxBodyBytes", "maxMessageBytes":
			smaller := before.raw != "" && after.raw != "" && lessNumber(after.raw, before.raw)
			raises = !smaller
		}

		out = append(out, Change{
			Area:   AreaRoute,
			Kind:   kindOf(before.raw == "", after.raw == ""),
			Name:   id,
			Field:  name,
			From:   before.shown,
			To:     after.shown,
			Raises: raises || isOpen(cur),
			Open:   isOpen(cur),
		})
	}

	return out
}

func lessNumber(a, b string) bool {
	x, _ := strconv.ParseInt(a, 10, 64)
	y, _ := strconv.ParseInt(b, 10, 64)

	return x < y
}
