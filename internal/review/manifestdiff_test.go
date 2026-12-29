package review

import (
	"slices"
	"strconv"
	"testing"

	"github.com/eralde/mndw/daemon/contracts-go/manifest"
)

func route(id, access string) manifest.BackendRoute {
	return manifest.BackendRoute{ID: id, Transport: "http", Method: "GET", Path: id, Access: access, Command: "backend/" + id + ".sh"}
}

func summary(id, access string) string {
	return `access="` + access + `" command="backend/` + id + `.sh" transport="http" method="GET" path="` + id + `"`
}

func TestDiffNamesEveryKindOfChange(t *testing.T) {
	base := manifest.Manifest{
		Type:         manifest.TypePage,
		Route:        "/ping",
		Label:        "Ping",
		Entry:        "index.js",
		Frame:        true,
		Capabilities: []string{"events:wan", "mws-controller", "exec:ls,cat"},
		Backend: manifest.Backend{
			Kind:         manifest.BackendKindExec,
			Command:      "backend/run",
			Args:         []string{"--a", "--read-only"},
			Packages:     []string{"jq", "curl"},
			HostServices: map[string]int{"core": 1, "files": 2},
			Routes:       []manifest.BackendRoute{route("status", ""), route("old", "")},
		},
	}

	edit := func(change func(m *manifest.Manifest)) manifest.Manifest {
		m := base
		m.Capabilities = slices.Clone(base.Capabilities)
		m.Backend.Args = slices.Clone(base.Backend.Args)
		m.Backend.Packages = slices.Clone(base.Backend.Packages)
		m.Backend.Routes = slices.Clone(base.Backend.Routes)
		m.Backend.HostServices = map[string]int{"core": 1, "files": 2}

		change(&m)

		return m
	}

	for _, row := range []struct {
		name string
		cur  manifest.Manifest
		want []Change
	}{
		{"nothing changed", edit(func(*manifest.Manifest) {}), nil},
		{
			"a capability added",
			edit(func(m *manifest.Manifest) { m.Capabilities = append(m.Capabilities, "events:wifi") }),
			[]Change{{Area: AreaCapability, Kind: KindAdded, Name: "events:wifi", Raises: true}},
		},
		{
			"a capability removed",
			edit(func(m *manifest.Manifest) { m.Capabilities = []string{"mws-controller", "exec:ls,cat"} }),
			[]Change{{Area: AreaCapability, Kind: KindRemoved, Name: "events:wan"}},
		},
		{
			"one more program among many in exec has a line of its own",
			edit(func(m *manifest.Manifest) { m.Capabilities = []string{"events:wan", "mws-controller", "exec:ls,sh"} }),
			[]Change{
				{Area: AreaCapability, Kind: KindAdded, Name: "exec:sh", Raises: true},
				{Area: AreaCapability, Kind: KindRemoved, Name: "exec:cat"},
			},
		},
		{
			"a device condition added narrows and is not highlighted",
			edit(func(m *manifest.Manifest) { m.Capabilities = []string{"events:wan", "exec:ls,cat"} }),
			[]Change{{Area: AreaCapability, Kind: KindRemoved, Name: "mws-controller", Raises: true}},
		},
		{
			"a package added and one removed",
			edit(func(m *manifest.Manifest) { m.Backend.Packages = []string{"jq", "ttyd"} }),
			[]Change{
				{Area: AreaPackage, Kind: KindAdded, Name: "ttyd", Raises: true},
				{Area: AreaPackage, Kind: KindRemoved, Name: "curl"},
			},
		},
		{
			"the kind of backend changed; a service runs alone by default",
			edit(func(m *manifest.Manifest) { m.Backend.Kind = manifest.BackendKindService }),
			[]Change{
				{Area: AreaBackend, Kind: KindChanged, Field: "kind", From: "exec", To: "service", Raises: true},
				{Area: AreaBackend, Kind: KindAdded, Field: "runtime", To: "native-standalone", Raises: true},
			},
		},
		{
			"the command changed",
			edit(func(m *manifest.Manifest) { m.Backend.Command = "backend/other" }),
			[]Change{{Area: AreaBackend, Kind: KindChanged, Field: "command", From: "backend/run", To: "backend/other", Raises: true}},
		},
		{
			"a command cleared raises nothing",
			edit(func(m *manifest.Manifest) { m.Backend.Command = "" }),
			[]Change{{Area: AreaBackend, Kind: KindRemoved, Field: "command", From: "backend/run"}},
		},
		{
			"arguments: the list is compared, not its text",
			edit(func(m *manifest.Manifest) { m.Backend.Args = []string{"--a --read-only"} }),
			[]Change{{Area: AreaBackend, Kind: KindChanged, Field: "args", From: `"--a" "--read-only"`, To: `"--a --read-only"`, Raises: true}},
		},
		{
			"an argument dropped can remove a limit",
			edit(func(m *manifest.Manifest) { m.Backend.Args = []string{"--a"} }),
			[]Change{{Area: AreaBackend, Kind: KindChanged, Field: "args", From: `"--a" "--read-only"`, To: `"--a"`, Raises: true}},
		},
		{
			"all arguments dropped",
			edit(func(m *manifest.Manifest) { m.Backend.Args = nil }),
			[]Change{{Area: AreaBackend, Kind: KindRemoved, Field: "args", From: `"--a" "--read-only"`, Raises: true}},
		},
		{
			"the protocol version raises nothing",
			edit(func(m *manifest.Manifest) { m.Backend.ProtocolVersion = 2 }),
			[]Change{{Area: AreaBackend, Kind: KindAdded, Field: "protocolVersion", To: "2"}},
		},
		{
			"a host service added, raised and removed",
			edit(func(m *manifest.Manifest) { m.Backend.HostServices = map[string]int{"core": 2, "net": 1} }),
			[]Change{
				{Area: AreaService, Kind: KindChanged, Name: "core", From: "1", To: "2", Raises: true},
				{Area: AreaService, Kind: KindAdded, Name: "net", To: "1", Raises: true},
				{Area: AreaService, Kind: KindRemoved, Name: "files", From: "2"},
			},
		},
		{
			"a host service lowered",
			edit(func(m *manifest.Manifest) { m.Backend.HostServices = map[string]int{"core": 1, "files": 1} }),
			[]Change{{Area: AreaService, Kind: KindChanged, Name: "files", From: "2", To: "1"}},
		},
		{
			"routes added: the open one comes first",
			edit(func(m *manifest.Manifest) {
				m.Backend.Routes = append(m.Backend.Routes, route("more", "session"), route("health", "public"))
			}),
			[]Change{
				{Area: AreaRoute, Kind: KindAdded, Name: "health", To: summary("health", "public"), Raises: true, Open: true},
				{Area: AreaRoute, Kind: KindAdded, Name: "more", To: summary("more", "session"), Raises: true},
			},
		},
		{
			"a route opened to everybody",
			edit(func(m *manifest.Manifest) { m.Backend.Routes[0].Access = "public" }),
			[]Change{{Area: AreaRoute, Kind: KindChanged, Name: "status", Field: "access", From: `"session"`, To: `"public"`, Raises: true, Open: true}},
		},
		{
			"the command of a route and its path put a new program or place behind the same id",
			edit(func(m *manifest.Manifest) {
				m.Backend.Routes[0].Command, m.Backend.Routes[0].Path = "backend/x.sh", "other"
			}),
			[]Change{
				{Area: AreaRoute, Kind: KindChanged, Name: "status", Field: "command", From: `"backend/status.sh"`, To: `"backend/x.sh"`, Raises: true},
				{Area: AreaRoute, Kind: KindChanged, Name: "status", Field: "path", From: `"status"`, To: `"other"`, Raises: true},
			},
		},
		{
			"protocols are compared as a list",
			edit(func(m *manifest.Manifest) { m.Backend.Routes[0].Protocols = []string{"a", "b"} }),
			[]Change{{Area: AreaRoute, Kind: KindAdded, Name: "status", Field: "protocols", To: `"a", "b"`, Raises: true}},
		},
		{
			"a limit that is set raises",
			edit(func(m *manifest.Manifest) {
				m.Backend.Routes[0].MaxBodyBytes, m.Backend.Routes[1].MaxBodyBytes = 2048, 1024
			}),
			[]Change{
				{Area: AreaRoute, Kind: KindAdded, Name: "old", Field: "maxBodyBytes", To: "1024", Raises: true},
				{Area: AreaRoute, Kind: KindAdded, Name: "status", Field: "maxBodyBytes", To: "2048", Raises: true},
			},
		},
		{
			"a route removed",
			edit(func(m *manifest.Manifest) { m.Backend.Routes = m.Backend.Routes[:1] }),
			[]Change{{Area: AreaRoute, Kind: KindRemoved, Name: "old", From: summary("old", "session")}},
		},
		{
			"what the user sees and where the page lives are plain lines",
			edit(func(m *manifest.Manifest) {
				m.Type, m.Route, m.Label, m.Entry, m.Frame = manifest.TypeWidget, "/pong", "System update", "other.js", false
				m.Description, m.RemovalNote = "d", "run this first"
			}),
			[]Change{
				{Area: AreaPlugin, Kind: KindChanged, Field: "type", From: "page", To: "widget"},
				{Area: AreaPlugin, Kind: KindChanged, Field: "route", From: "/ping", To: "/pong"},
				{Area: AreaPlugin, Kind: KindChanged, Field: "label", From: "Ping", To: "System update"},
				{Area: AreaPlugin, Kind: KindAdded, Field: "description", To: "d"},
				{Area: AreaPlugin, Kind: KindAdded, Field: "removalNote", To: "run this first"},
				{Area: AreaPlugin, Kind: KindChanged, Field: "entry", From: "index.js", To: "other.js"},
				{Area: AreaPlugin, Kind: KindChanged, Field: "frame", From: "true", To: "false"},
			},
		},
	} {
		t.Run(row.name, func(t *testing.T) {
			got := Diff(&base, &row.cur)

			if !slices.Equal(got, row.want) {
				t.Errorf("got  %+v\nwant %+v", got, row.want)
			}
		})
	}
}

func TestARemovedRuntimeIsMoreRightsAndAClosedRouteOrASmallerLimitIsNot(t *testing.T) {
	prev := manifest.Manifest{Backend: manifest.Backend{Kind: manifest.BackendKindService, Runtime: "embedded-lua"}}
	cur := manifest.Manifest{Backend: manifest.Backend{Kind: manifest.BackendKindService}}

	want := []Change{{Area: AreaBackend, Kind: KindChanged, Field: "runtime", From: "embedded-lua", To: "native-standalone", Raises: true}}

	if got := Diff(&prev, &cur); !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}

	prev = manifest.Manifest{Backend: manifest.Backend{Routes: []manifest.BackendRoute{{ID: "a", Access: "public", MaxBodyBytes: 2048, MaxMessageBytes: 100}}}}
	cur = manifest.Manifest{Backend: manifest.Backend{Routes: []manifest.BackendRoute{{ID: "a", MaxBodyBytes: 1024, MaxMessageBytes: 200}}}}

	want = []Change{
		{Area: AreaRoute, Kind: KindChanged, Name: "a", Field: "maxMessageBytes", From: "100", To: "200", Raises: true},
		{Area: AreaRoute, Kind: KindChanged, Name: "a", Field: "access", From: `"public"`, To: `"session"`},
		{Area: AreaRoute, Kind: KindChanged, Name: "a", Field: "maxBodyBytes", From: "2048", To: "1024"},
	}

	if got := Diff(&prev, &cur); !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestEveryLineOfAnOpenRouteComesFirstWhateverTheOrderOfTheManifest(t *testing.T) {
	cur := manifest.Manifest{Capabilities: []string{"events:wan"}, Label: "x"}

	for i := range 250 {
		cur.Backend.Packages = append(cur.Backend.Packages, "package-"+strconv.Itoa(i))
	}

	cur.Backend.Routes = []manifest.BackendRoute{route("health", "public")}

	got := Diff(nil, &cur)

	if len(got) != 254 || !got[0].Open || got[1].Raises != true || got[len(got)-1].Raises {
		t.Fatalf("%d lines, first %+v, last %+v", len(got), got[0], got[len(got)-1])
	}
}

func TestWithoutAnEarlierVersionEverythingIsAsked(t *testing.T) {
	cur := manifest.Manifest{
		Frame:        true,
		Capabilities: []string{"events:wan"},
		Backend: manifest.Backend{
			Kind:     manifest.BackendKindService,
			Packages: []string{"jq"},
			Routes:   []manifest.BackendRoute{route("health", "public")},
		},
	}

	got := Diff(nil, &cur)

	for _, change := range got {
		if change.Kind != KindAdded {
			t.Errorf("%+v is not an addition", change)
		}
	}

	// The route first, then the capability, the kind and the runtime of the backend, and the package.
	if len(got) != 5 || !got[0].Open || got[len(got)-1].Name != "jq" {
		t.Errorf("got %+v", got)
	}
}

func TestADeviceConditionAddedNarrowsAndIsNotHighlighted(t *testing.T) {
	prev := manifest.Manifest{Capabilities: []string{"events:wan"}}
	cur := manifest.Manifest{Capabilities: []string{"events:wan", "mws-controller"}}

	want := []Change{{Area: AreaCapability, Kind: KindAdded, Name: "mws-controller"}}

	if got := Diff(&prev, &cur); !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestProtocolsAndOpenRoutesAreComparedPartByPart(t *testing.T) {
	prev := manifest.Manifest{Backend: manifest.Backend{Routes: []manifest.BackendRoute{
		{ID: "a", Protocols: []string{"x", "y"}},
		{ID: "b", Access: "public", MaxBodyBytes: 2048},
	}}}
	cur := manifest.Manifest{Backend: manifest.Backend{Routes: []manifest.BackendRoute{
		{ID: "a", Protocols: []string{"x,y"}},
		{ID: "b", Access: "public", MaxBodyBytes: 1024},
	}}}

	want := []Change{
		{Area: AreaRoute, Kind: KindChanged, Name: "b", Field: "maxBodyBytes", From: "2048", To: "1024", Raises: true, Open: true},
		{Area: AreaRoute, Kind: KindChanged, Name: "a", Field: "protocols", From: `"x", "y"`, To: `"x,y"`, Raises: true},
	}

	if got := Diff(&prev, &cur); !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestADroppedRouteLimitRaisesAndSoDoesTheNewestPartOfAnOpenRoute(t *testing.T) {
	prev := manifest.Manifest{Backend: manifest.Backend{Routes: []manifest.BackendRoute{{ID: "a", MaxBodyBytes: 2048, MaxMessageBytes: 10}}}}
	cur := manifest.Manifest{Backend: manifest.Backend{Routes: []manifest.BackendRoute{{ID: "a"}}}}

	want := []Change{
		{Area: AreaRoute, Kind: KindRemoved, Name: "a", Field: "maxBodyBytes", From: "2048", Raises: true},
		{Area: AreaRoute, Kind: KindRemoved, Name: "a", Field: "maxMessageBytes", From: "10", Raises: true},
	}

	if got := Diff(&prev, &cur); !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestWhatTheUserSeesComesBeforeTheOtherPlainLines(t *testing.T) {
	prev := manifest.Manifest{Label: "Ping", Backend: manifest.Backend{Packages: []string{"a", "b", "c"}}}
	cur := manifest.Manifest{Label: "System update"}

	got := Diff(&prev, &cur)

	if len(got) < 4 || got[0].Field != "label" || got[1].Area != AreaPackage {
		t.Errorf("got %+v", got)
	}
}
