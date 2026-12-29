package plugins

import (
	"errors"
	"testing"
)

func TestAnOperatorFreesANameWithoutAnApprovedVersionAndSomebodyElseTakesItAtOnce(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")
	other := env.register(t, 1, "other-widget")
	id := env.waiting(t, plugin)

	env.decide(t, id, "rejected", "no")

	var asked Freed

	freed, err := Free(t.Context(), env.Store, "sample-widget", func(f Freed) bool {
		asked = f

		return true
	})
	if err != nil {
		t.Fatal(err)
	}

	if freed.Name != "sample-widget" || freed.Email != "author1@example.org" || freed.AccountID != 1 || asked != freed {
		t.Fatalf("the operator is told the name and the holder: %+v", freed)
	}

	if _, err = env.svc.get(t.Context(), 1, plugin); !errors.Is(err, ErrNotFound) {
		t.Fatalf("the old author no longer has it: %v", err)
	}

	if _, err = createPlugin(t, env.svc, 2, "sample-widget"); err != nil {
		t.Fatalf("somebody else can register it at once: %v", err)
	}

	if _, err = env.svc.get(t.Context(), 1, other); err != nil {
		t.Fatalf("the other names of the holder stay: %v", err)
	}

	// What happens after "Give up this name" happens here: the closed submission stays, with no registration, and its
	// build job and files stay with it.
	if rowCount(t, env.Env, "SELECT COUNT(*) FROM plugin_submissions WHERE id = ? AND registration_id IS NULL", id) != 1 ||
		rowCount(t, env.Env, "SELECT COUNT(*) FROM build_jobs WHERE id = (SELECT job_id FROM plugin_submissions WHERE id = ?)", id) != 1 {
		t.Fatal("the closed submission and its job stay")
	}
}

func TestAnOperatorCannotFreeWhatMustStay(t *testing.T) {
	env := newSubmitEnv(t)
	approved := env.register(t, 1, "approved-widget")
	busy := env.register(t, 1, "busy-widget")

	if err := markApproved(t.Context(), env.svc, approved); err != nil {
		t.Fatal(err)
	}

	env.submit(t, 1, busy, "v1.0.0")

	for _, row := range []struct {
		name string
		want error
	}{
		{"approved-widget", ErrNameApproved},
		{"busy-widget", ErrSubmissionOpen},
		{"missing-widget", ErrNameUnknown},
	} {
		if _, err := Free(t.Context(), env.Store, row.name, nil); !errors.Is(err, row.want) {
			t.Fatalf("%s: %v, want %v", row.name, err, row.want)
		}
	}

	var lookalike *NameLookalikeError

	if _, err := Free(t.Context(), env.Store, "busy-widget-", nil); !errors.As(err, &lookalike) || lookalike.Exact != "busy-widget" {
		t.Fatalf("a look-alike names the exact name: %v", err)
	}

	if rowCount(t, env.Env, "SELECT COUNT(*) FROM plugin_registrations") != 2 {
		t.Fatal("a refusal removes nothing")
	}
}

func TestAnOperatorWhoDoesNotConfirmFreesNothingAndASubmissionMadeWhileAskingStopsIt(t *testing.T) {
	env := newSubmitEnv(t)
	plugin := env.register(t, 1, "sample-widget")

	if _, err := Free(t.Context(), env.Store, "sample-widget", func(Freed) bool { return false }); !errors.Is(err, ErrNotConfirmed) {
		t.Fatalf("no confirmation, no change: %v", err)
	}

	// The author sends a version while the operator is deciding: the check is made again before the row goes.
	_, err := Free(t.Context(), env.Store, "sample-widget", func(Freed) bool {
		env.submit(t, 1, plugin, "v1.0.0")

		return true
	})
	if !errors.Is(err, ErrSubmissionOpen) {
		t.Fatalf("an open submission stops it: %v", err)
	}

	if rowCount(t, env.Env, "SELECT COUNT(*) FROM plugin_registrations WHERE id = ?", plugin) != 1 {
		t.Fatal("the name stays")
	}
}

func TestAConfirmationIsForTheRegistrationItWasAskedAbout(t *testing.T) {
	t.Run("given up and registered by somebody else", func(t *testing.T) {
		env := newSubmitEnv(t)
		plugin := env.register(t, 1, "sample-widget")

		_, err := Free(t.Context(), env.Store, "sample-widget", func(Freed) bool {
			if releaseErr := env.svc.release(t.Context(), 1, plugin); releaseErr != nil {
				t.Fatal(releaseErr)
			}

			env.register(t, 2, "sample-widget")

			return true
		})
		if !errors.Is(err, ErrChangedHands) {
			t.Fatalf("the name changed hands: %v", err)
		}

		if rowCount(t, env.Env, "SELECT COUNT(*) FROM plugin_registrations WHERE account_id = 2 AND name = 'sample-widget'") != 1 {
			t.Fatal("the new holder keeps the name")
		}
	})

	t.Run("approved while the operator is asked", func(t *testing.T) {
		env := newSubmitEnv(t)
		plugin := env.register(t, 1, "sample-widget")

		_, err := Free(t.Context(), env.Store, "sample-widget", func(Freed) bool {
			if approveErr := markApproved(t.Context(), env.svc, plugin); approveErr != nil {
				t.Fatal(approveErr)
			}

			return true
		})
		if !errors.Is(err, ErrNameApproved) {
			t.Fatalf("an approval during the prompt stops it: %v", err)
		}

		if rowCount(t, env.Env, "SELECT COUNT(*) FROM plugin_registrations WHERE id = ?", plugin) != 1 {
			t.Fatal("the name stays")
		}
	})
}
