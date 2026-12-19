package catalog

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"slices"
)

// The admin console's "Set up your server" flow (FIRST-RUN-PLAN.md Phase F1):
// which of its steps an admin finished or skipped, whether the flow is over and
// whether its Overview card was dismissed. Server-wide, in server_state (the
// pattern of support.go); migration 0053 marks a server upgraded from a release
// without the flow as set up. Everything a step sets goes through the ordinary
// admin APIs, so this records progress only.

// setupKey is the flow's row in server_state.
const setupKey = "setup_state"

// SetupSteps are the flow's step ids, in the order the console shows them.
// The admin's own account comes first (server#369) and the phone last, once the
// server has its books and its address.
var SetupSteps = []string{"account", "folder", "naming", "metadata", "reach", "abs", "backups", "bridge", "phone"}

// A step's recorded outcome. A step with neither hasn't been seen yet.
const (
	SetupStepDone    = "done"
	SetupStepSkipped = "skipped"
)

// ErrInvalidSetupStep is returned by UpdateSetupState for a step id that isn't
// one of SetupSteps, or an outcome that isn't done or skipped.
var ErrInvalidSetupStep = errors.New("invalid setup step")

// SetupState is the flow's progress. A server with no row is a fresh one: not
// finished, nothing dismissed, no step seen.
type SetupState struct {
	Finished  bool              `json:"finished"`
	Dismissed bool              `json:"dismissed"`
	Steps     map[string]string `json:"steps"`
}

// SetupPatch is the fields an update sets; the rest keep their value. Steps
// merge: an id it names takes the new outcome, the others stay. It is also PUT
// /admin/setup's body.
type SetupPatch struct {
	Finished  *bool             `json:"finished"`
	Dismissed *bool             `json:"dismissed"`
	Steps     map[string]string `json:"steps"`
}

// SetupState reads the flow's progress (Steps never nil).
func (c *Catalog) SetupState(ctx context.Context) (SetupState, error) {
	return readSetupState(ctx, c.db)
}

func readSetupState(ctx context.Context, q querier) (SetupState, error) {
	st, err := getServerState[SetupState](ctx, q, setupKey)
	if st.Steps == nil {
		st.Steps = map[string]string{}
	}
	return st, err
}

// UpdateSetupState merges p into the flow's progress in one transaction and
// returns what it stored. ErrInvalidSetupStep (nothing stored) for a step id or
// outcome it doesn't know. The patch that finishes the flow also marks every
// step still without an outcome (passed over in the stepper, or never reached;
// a step another tab recorded keeps its own): the folder step done when the
// server has a books library, whoever added it, the rest skipped, so the
// Overview card lists what is left (server#183: the console sends only the
// step it leaves).
func (c *Catalog) UpdateSetupState(ctx context.Context, p SetupPatch) (SetupState, error) {
	for id, outcome := range p.Steps {
		if !slices.Contains(SetupSteps, id) {
			return SetupState{}, fmt.Errorf("%w: unknown step %q", ErrInvalidSetupStep, id)
		}
		if outcome != SetupStepDone && outcome != SetupStepSkipped {
			return SetupState{}, fmt.Errorf("%w: %q must be %q or %q", ErrInvalidSetupStep, id, SetupStepDone, SetupStepSkipped)
		}
	}
	return c.changeSetupState(ctx, "UpdateSetupState", func(st *SetupState) (store, finishing bool) {
		finishing = p.Finished != nil && *p.Finished && !st.Finished
		if p.Finished != nil {
			st.Finished = *p.Finished
		}
		if p.Dismissed != nil {
			st.Dismissed = *p.Dismissed
		}
		maps.Copy(st.Steps, p.Steps)
		return true, finishing
	})
}

// SkipSetup finishes and dismisses the flow for a server whose config skips it
// (setup.skip, server#184: a scripted install, a demo), marking each step
// without an outcome as finishing it does. One transaction; a finished flow is
// left as it is (skipped false), so a later start never undoes an admin's
// reopened card.
func (c *Catalog) SkipSetup(ctx context.Context) (skipped bool, err error) {
	_, err = c.changeSetupState(ctx, "SkipSetup", func(st *SetupState) (store, finishing bool) {
		if st.Finished {
			return false, false
		}
		st.Finished, st.Dismissed = true, true
		skipped = true
		return true, true
	})
	return skipped && err == nil, err
}

// changeSetupState reads the flow's progress, lets change edit it and stores
// the result, in one transaction, returning the progress as it left it.
// change says whether to store anything, and whether the edit finishes the
// flow, which marks every step still without an outcome (fillUnmarkedSteps).
func (c *Catalog) changeSetupState(ctx context.Context, op string, change func(*SetupState) (store, finishing bool)) (SetupState, error) {
	var st SetupState
	err := c.db.WithTx(ctx, op, func(tx *sql.Tx) error {
		var err error
		if st, err = readSetupState(ctx, tx); err != nil {
			return err
		}
		store, finishing := change(&st)
		if !store {
			return nil
		}
		if finishing {
			if err := fillUnmarkedSteps(ctx, tx, st.Steps); err != nil {
				return err
			}
		}
		return putServerState(ctx, tx, setupKey, st, c.stamp())
	})
	if err != nil {
		return SetupState{}, err
	}
	return st, nil
}

// fillUnmarkedSteps gives every step in steps without an outcome the one
// finishing the flow records: done for the folder step once a books library
// exists (a podcast library holds no books), skipped for the rest.
func fillUnmarkedSteps(ctx context.Context, q querier, steps map[string]string) error {
	var hasBooks bool
	if err := q.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM libraries WHERE kind = ?)`, KindBooks).Scan(&hasBooks); err != nil {
		return fmt.Errorf("books library: %w", err)
	}
	for _, id := range SetupSteps {
		if steps[id] != "" {
			continue
		}
		steps[id] = SetupStepSkipped
		if id == "folder" && hasBooks {
			steps[id] = SetupStepDone
		}
	}
	return nil
}

// CheckLibraryRoot is the create's and the edit's root check for lib (its Root
// and Kind, and its ID when it is stored already), writing nothing: the setup
// flow's folder preview, and what a podcast library's folder is asked before it
// is walked (library.CheckPodcastRoot). ErrRootOverlaps where the write would
// refuse it (checkLibraryRoot, read outside the writer, so a write racing it is
// still checked again when it runs), else the name of another library already at
// exactly this root ("" for none), which is allowed between books libraries.
func (c *Catalog) CheckLibraryRoot(ctx context.Context, lib Library) (sameRoot string, err error) {
	resolved, err := c.resolveRoots(ctx, lib)
	if err != nil {
		return "", err
	}
	return checkLibraryRoot(ctx, c.db, lib, resolved)
}

// ScannedNames are a book's names as a library resolves them from what the scan
// read, before enrichment and overrides: the setup flow's naming preview.
type ScannedNames struct {
	Title    string `json:"title"`
	Author   string `json:"author"`
	Narrator string `json:"narrator"`
	Series   string `json:"series"`
	Position string `json:"position"`
}

// ResolveScanned is what a library whose metadata source is source
// (MetadataFromTags or MetadataFromPath) shows for b, a book as the scan read it
// and has not stored (its rel path, folder flag, names and Audiobookshelf file):
// the same layers a stored book's scan values go through (bookLayers.scannedFields,
// with today's path baseline), so the preview and the library never disagree.
func ResolveScanned(b *Book, source string) ScannedNames {
	scanned := fieldsOf(b)
	maps.DeleteFunc(scanned, func(_, v string) bool { return v == "" })
	l := &bookLayers{
		path: b.RelPath, isFolder: b.IsFolder, preferPath: source == MetadataFromPath,
		scanned: scanned, abs: bookFields{}, pathRev: scannedRev,
	}
	if b.IsFolder {
		l.abs = absFields(b.ABS.File)
	}
	f, _, _, _ := l.scannedFields()
	return ScannedNames{
		Title: f[FieldTitle], Author: f[FieldAuthor], Narrator: f[FieldNarrator],
		Series: f[FieldSeries], Position: f[FieldSeriesIndex],
	}
}

// regionChosenKey is server_state's row saying an admin saved the preferred
// Audible marketplace (metadata.region) from the console, "No preference"
// included (server#192).
const regionChosenKey = "metadata_region_chosen"

// RegionChosen reports whether an admin ever saved metadata.region from the
// console (NoteRegionChosen). With a value in config.yaml or the environment
// it was chosen there too: the caller checks that.
func (c *Catalog) RegionChosen(ctx context.Context) (bool, error) {
	return getServerState[bool](ctx, c.db, regionChosenKey)
}

// NoteRegionChosen records that an admin saved metadata.region; once is enough.
func (c *Catalog) NoteRegionChosen(ctx context.Context) error {
	if done, err := c.RegionChosen(ctx); err != nil || done {
		return err
	}
	return putServerState(ctx, c.db, regionChosenKey, true, c.stamp())
}
