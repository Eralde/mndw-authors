package plugins

import (
	"encoding/json"
	"errors"
	"strings"

	"github.com/eralde/mndw/daemon/contracts-go/manifest"
)

const maxPluginNameLength = 64

var (
	ErrNameInvalid   = errors.New("plugin name is invalid")
	ErrNameTaken     = errors.New("plugin name is already registered")
	ErrNameReserved  = errors.New("plugin name is reserved")
	ErrNameBuiltin   = errors.New("plugin name belongs to a built-in plugin")
	ErrNameLookalike = errors.New("plugin name looks like another plugin name")
)

type nameProbe struct {
	ManifestVersion int    `json:"manifestVersion"`
	Name            string `json:"name"`
	Version         string `json:"version"`
	Type            string `json:"type"`
	Label           string `json:"label"`
	Entry           string `json:"entry"`
	Size            struct {
		W float64 `json:"w"`
		H float64 `json:"h"`
	} `json:"size"`
}

func validateName(name string) error {
	if len(name) == 0 || len(name) > maxPluginNameLength {
		return ErrNameInvalid
	}

	probe := nameProbe{
		ManifestVersion: 1,
		Name:            name,
		Version:         "1.0.0",
		Type:            "widget",
		Label:           "Plugin",
		Entry:           "index.js",
		Size: struct {
			W float64 `json:"w"`
			H float64 `json:"h"`
		}{W: 4, H: 3},
	}

	data, err := json.Marshal(probe)
	if err != nil {
		return ErrNameInvalid
	}

	if _, err = manifest.Validate(data); err != nil {
		return ErrNameInvalid
	}

	return nil
}

// foldLetters lowercases a name and replaces the letters that look alike, in the direction that does not depend on
// where a run starts ("m" and "w" become two letters, never the reverse). Hyphens stay.
func foldLetters(name string) string {
	return strings.NewReplacer("0", "o", "1", "l", "i", "l", "m", "rn", "w", "vv").Replace(strings.ToLower(name))
}

// foldName gives every name comparison the same case and look-alike rules, and drops the hyphens, so
// "file-browser", "filebrowser" and "filebrowser-" are one name. The result is stored in the database: a change of
// this function needs a migration.
func foldName(name string) string {
	return strings.ReplaceAll(foldLetters(name), "-", "")
}

// reservedStart is the start no author may use: "mndw" itself and every name that begins "mndw-".
const reservedStart = "mndw-"

// validateReservedName refuses the names that belong to the project: built-in names, the reserved names of the settings
// and the reserved start.
func (s *Service) validateReservedName(name string) error {
	folded := foldName(name)

	if canonical, ok := s.builtins[folded]; ok {
		if name == canonical {
			return ErrNameBuiltin
		}

		return ErrNameLookalike
	}

	if canonical, ok := s.reserved[folded]; ok {
		if name == canonical {
			return ErrNameReserved
		}

		return ErrNameLookalike
	}

	// The start is compared with the hyphens still in place: "mndwx" is another name and stays allowed, while
	// "mndw-x", "Mndw--x" and look-alike spellings of the start ("rnndw-x") are reserved.
	letters := foldLetters(name)
	start := foldLetters(reservedStart)

	if letters == strings.TrimSuffix(start, "-") || strings.HasPrefix(letters, start) {
		return ErrNameReserved
	}

	return nil
}
