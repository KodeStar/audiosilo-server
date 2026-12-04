package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/kodestar/audiosilo-server/internal/catalog"
	"github.com/kodestar/audiosilo-server/internal/config"
)

// Server settings, surfaced in the admin console's Server > Settings. Transport
// only: config.Config's settings table says what each setting is, how it is
// checked, which AUDIOSILO_* variable overrides it and whether it waits for a
// restart. A save builds a new config, writes config.yaml and swaps it in whole
// (a.live), so a setting that applies at once does so for the next request; a
// restart setting is saved and listed under restart_pending until the server
// starts again with it.

// metadataOn reports whether the community metadata lookup is live: the service
// was constructed (base_url was valid at start) AND it is switched on. The /meta
// handler and the `metadata` capability both gate on this.
func (a *API) metadataOn() bool { return a.meta != nil && a.config().Metadata.Enabled }

// metadataOff answers the admin console's community-metadata endpoints while the
// lookup is off: true when it wrote the 404 metadata_off, so the handler stops.
func (a *API) metadataOff(w http.ResponseWriter) bool {
	if a.metadataOn() {
		return false
	}
	writeErrorCode(w, http.StatusNotFound, codeMetadataOff, "community metadata is turned off")
	return true
}

// settingsEnvelope is the GET/PATCH answer: each section's saved settings, plus
// what the console needs to show them honestly.
//
//	{"general": {...}, "network": {...}, "players": {...}, "metadata": {...}, "demo": {...},
//	 "locked": {"network.tls_mode": "AUDIOSILO_TLS_MODE"},
//	 "restart_settings": ["network.bind", ...], "restart_pending": ["network.bind"]}
//
// Read-only facts ride along in their sections: metadata.available (the service
// exists, so the switch can turn on), metadata.upcoming_window_days (how long a
// release counts as new: config upcoming.window_days as running, a restart
// setting; server#279), metadata.upcoming_status and
// metadata.report_status (the two daily jobs' last runs, when the job exists;
// metadata.report_unknown, the report's switch, is left out without its job),
// metadata.region_chosen (regionChosen), players.web_player (where /web is served
// from: "embedded", "dir" or ""), demo.max_users_default (the cap while max_users
// is null), household.max_members_default/_min/_max (the cap's default and
// range), signin.client_secret_set (never the secret) and
// signin.scopes_default/username_claim_default/groups_claim_default (what an
// empty provider field stands for). The modules section is each managed module's toggle (modules.go; GET
// /admin/modules says more about each).
func (a *API) settingsEnvelope() map[string]any {
	saved := a.config().saved
	sections := saved.Settings()
	sections["metadata"]["available"] = a.meta != nil
	sections["metadata"]["region_chosen"] = a.regionChosen(saved)
	sections["metadata"]["upcoming_window_days"] = a.config().Upcoming.Window()
	if st := a.upcomingStatus(context.Background()); st != nil {
		sections["metadata"]["upcoming_status"] = st
	}
	if st := a.reportStatus(context.Background()); st != nil {
		sections["metadata"]["report_status"] = st
	}
	if a.coverage == nil {
		// No report job on this server (a demo server, or no metadata service):
		// no switch for the console to show (server#314).
		delete(sections["metadata"], "report_unknown")
	}
	sections["players"]["web_player"] = a.playerSource
	sections["demo"]["max_users_default"] = config.DefaultDemoMaxUsers
	sections["household"]["max_members_default"] = config.DefaultMaxMembers
	sections["household"]["max_members_min"] = config.MinMaxMembers
	sections["household"]["max_members_max"] = config.MaxMaxMembers
	// Whether a client secret is set, never the secret.
	sections["signin"]["client_secret_set"] = saved.Auth.OIDC.SecretSet()
	// The defaults as asked for now: groups only with a group policy.
	sections["signin"]["scopes_default"] = config.OIDCScopes(nil, saved.Auth.OIDC.GroupPolicy())
	sections["signin"]["username_claim_default"] = config.DefaultOIDCUsernameClaim
	sections["signin"]["groups_claim_default"] = config.DefaultOIDCGroupsClaim
	out := map[string]any{
		"locked":           saved.Locked(),
		"restart_settings": config.RestartSettings(),
		"restart_pending":  saved.RestartPending(a.boot),
	}
	for name, fields := range sections {
		out[name] = fields
	}
	return out
}

// handleGetSettings returns the settings (admin only).
func (a *API) handleGetSettings(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.settingsEnvelope())
}

// handleUpdateSettings changes settings and persists them (admin only). The body
// has the GET envelope's shape with only the settings to change:
// {"general": {"name": "Hearthside"}}. All or nothing: one refused setting (400
// invalid_setting / unknown_setting / setting_read_only, 409 setting_locked, each
// with "field") leaves everything as it was.
func (a *API) handleUpdateSettings(w http.ResponseWriter, r *http.Request) {
	var patch map[string]map[string]json.RawMessage
	if err := decodeJSON(r, &patch, 0); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request")
		return
	}

	// One save at a time: read, change, write config.yaml, swap.
	a.settingsMu.Lock()
	defer a.settingsMu.Unlock()
	cur := a.config().saved
	next, err := cur.WithSettings(patch, config.Checks{
		MetadataAvailable: a.meta != nil,
		LibraryExists: func(name string) (bool, error) {
			_, err := a.cat.GetLibraryByName(r.Context(), name)
			if errors.Is(err, catalog.ErrNotFound) {
				return false, nil
			}
			return err == nil, err
		},
	})
	if err != nil {
		a.writeCatalogError(w, err, "settings: apply", "could not save settings")
		return
	}
	if err := next.Save(); err != nil {
		a.log.Error("persist settings failed", "err", err)
		writeError(w, http.StatusInternalServerError, "could not save settings")
		return
	}
	if next.Metadata.AutoMatch != cur.Metadata.AutoMatch {
		// Save and publish one switch change under settingsMu. Complete the
		// cursor write even when the client disconnects after the file was saved.
		ctx := context.WithoutCancel(r.Context())
		if next.Metadata.AutoMatch {
			err = a.autoMatch.SwitchedOn(ctx)
		} else {
			err = a.autoMatch.SwitchedOff(ctx)
		}
		if err != nil {
			if restoreErr := cur.Save(); restoreErr != nil {
				a.log.Error("restore settings failed", "err", restoreErr)
			}
			a.writeCatalogError(w, err, "prime automatic matching", "could not save settings")
			return
		}
	}
	a.live.Store(newLiveConfig(next, a.boot))
	if next.Metadata.Enabled != cur.Metadata.Enabled {
		a.autoMatch.MetadataChanged(next.Metadata.Enabled)
	} else if next.Metadata.AutoMatch != cur.Metadata.AutoMatch {
		a.autoMatch.Kick()
	}
	// A module turned on starts its background work, one turned off stops
	// (without waiting for it), now that the live config says so.
	a.syncModules()
	if a.rt.Updates != nil && next.UpdateCheck != cur.UpdateCheck {
		a.rt.Updates.SetEnabled(next.UpdateCheck)
	}
	if a.rt.Backups != nil && next.Backups != cur.Backups {
		a.rt.Backups.SetSettings(next.Backups.Schedule, next.Backups.Keep)
	}
	metadataOn := next.Metadata.Enabled && !cur.Metadata.Enabled
	// Metadata back on: the mirror's runner sleeps a minute between looks while
	// it is off, so wake it now for a check that came due meanwhile, and the
	// chapter checks pass at once rather than at their next interval.
	if a.mirror != nil && metadataOn {
		a.mirror.Wake()
	}
	if a.chapterChecks != nil && metadataOn {
		a.chapterChecks.Kick()
	}
	// Upcoming releases switched on (or metadata back on): run soon when no
	// run has succeeded for a day.
	if a.upcoming != nil && next.Metadata.Enabled && next.Upcoming.Enabled &&
		(!cur.Metadata.Enabled || !cur.Upcoming.Enabled) {
		a.upcoming.Wake()
	}
	// Metadata back on, the job switched on or not: a light run resolves the
	// works of the books indexed or retagged meanwhile (their other recordings
	// and /next ride on them, server#412) rather than up to a day later.
	if a.kickUpcoming != nil && metadataOn {
		a.kickUpcoming()
	}
	// The unknown-ASIN report switched on (or metadata back on): run now unless
	// it ran within the day.
	if a.coverage != nil && next.Metadata.Enabled && next.Metadata.ReportUnknown &&
		(!cur.Metadata.Enabled || !cur.Metadata.ReportUnknown) {
		a.coverage.Wake()
	}
	// A marketplace saved, even the one it already was: never chosen no more.
	if _, ok := patch["metadata"]["region"]; ok {
		if err := a.cat.NoteRegionChosen(r.Context()); err != nil {
			a.log.Warn("settings: noting the chosen marketplace failed", "err", err)
		}
	}
	if changes := config.ChangedSettings(cur, next); len(changes) > 0 {
		a.audit(r, "settings.update", "", map[string]any{"changes": changes})
	}
	writeJSON(w, http.StatusOK, a.settingsEnvelope())
}

// regionChosen is metadata.region_chosen: whether the preferred Audible
// marketplace was ever chosen, so the console's setup flow and Settings may
// offer the one nearest the admin only when it wasn't (server#192). Chosen: a
// value in config.yaml or the environment, or one an admin saved here ("No
// preference" too, catalog.NoteRegionChosen). A failed read counts as chosen:
// nothing is offered over a choice.
func (a *API) regionChosen(saved *config.Config) bool {
	if saved.Metadata.PreferredRegion() != "" {
		return true
	}
	if _, locked := saved.Locked()["metadata.region"]; locked {
		return true
	}
	chosen, err := a.cat.RegionChosen(context.Background())
	return err != nil || chosen
}
