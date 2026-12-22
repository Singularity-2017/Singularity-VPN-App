package update

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"singularity-vpn-app/internal/control_address"
)

// Config is everything an Updater needs.
type Config struct {
	Control_planes     func() []string // current base URLs; nil or empty skips that channel
	Control_plane_pins func() []string // optional SPKI TLS pins enforced on control plane channels only
	Fallback           string          // a mirror compiled into the build; empty means none
	Current_version string          // buildinfo.Version
	Keys            []ed25519.PublicKey
	Dir             string // private directory for state and staged files
	Http_client     *http.Client

	// Idle reports that no tunnel is carrying traffic, which is when a
	// non-urgent update may be applied.
	Idle func() bool

	// Apply hands a staged setup to svpn-swap. It returns once the swap
	// has been launched; the swap itself stops this service.
	Apply func(Staged) error

	// Offer_control_planes receives the control plane list and released_at
	// of the newest manifest that verified; nil ignores them.
	Offer_control_planes func(list []string, released_at time.Time)
	// Offer_control_planes_with_pins, when set, receives control_planes,
	// control_plane_pins, and released_at from the newest verified manifest
	// instead of Offer_control_planes.
	Offer_control_planes_with_pins func(list, pins []string, released_at time.Time)

	// On_change is called whenever the observable update status changes
	// (check started, download progress, staged ready, applying, error, or
	// auto-update toggled). Called outside internal locks.
	On_change func(Snapshot)

	Logger *slog.Logger
	Now    func() time.Time

	Check_interval   time.Duration // zero means six hours
	Retry_interval   time.Duration // after a failed check; zero means thirty minutes
	First_delay      time.Duration // zero means two minutes
	Apply_poll       time.Duration // how often a staged update looks for idle; zero means a minute
	Request_timeout  time.Duration // one manifest or signature fetch; zero means thirty seconds
	Download_timeout time.Duration // one setup download; zero means thirty minutes
	Stall_timeout    time.Duration // a download delivering nothing this long moves on; zero means a minute
	Swap_grace       time.Duration // how long a launched swap has to stop the service; zero means ten minutes
}

// A control plane silent this long may have moved: the next check comes
// early, at most once per early_check_gap, so an outage does not hammer
// the mirrors. See docs/adr/0001-control-plane-address.md.
const (
	silence_before_early_check = 30 * time.Minute
	early_check_gap            = time.Hour
)

// Phase names the updater's current activity.
type Phase string

const (
	Phase_disabled    Phase = "disabled"
	Phase_idle        Phase = "idle"
	Phase_checking    Phase = "checking"
	Phase_downloading Phase = "downloading"
	Phase_ready       Phase = "ready"
	Phase_applying    Phase = "applying"
	Phase_error       Phase = "error"
)

// Snapshot is the observable state of the updater for IPC and the UI.
type Snapshot struct {
	Enabled          bool       `json:"enabled"`
	Auto_update      bool       `json:"auto_update"`
	Phase            Phase      `json:"phase"`
	Current_version  string     `json:"current_version,omitempty"`
	Latest_version   string     `json:"latest_version,omitempty"`
	Staged_version   string     `json:"staged_version,omitempty"`
	Staged_urgent    bool       `json:"staged_urgent,omitempty"`
	Staged_released  *time.Time `json:"staged_released_at,omitempty"`
	Staged_size      int64      `json:"staged_size,omitempty"`
	Downloaded_bytes int64      `json:"downloaded_bytes,omitempty"`
	Total_bytes      int64      `json:"total_bytes,omitempty"`
	Last_checked_at  *time.Time `json:"last_checked_at,omitempty"`
	Last_error_code  string     `json:"last_error_code,omitempty"`
	Last_error       string     `json:"last_error,omitempty"`
	Failed_version   string     `json:"failed_version,omitempty"`
	Failed_at        *time.Time `json:"failed_at,omitempty"`
}

// Updater checks for, stages and applies new versions.
type Updater struct {
	config  Config
	current Version
	enabled bool
	logger  *slog.Logger

	op_mu sync.Mutex // serializes check, apply and state mutations

	status_mu        sync.RWMutex
	phase            Phase
	auto_update      bool
	latest_version   string
	staged           *Staged
	downloaded_bytes int64
	total_bytes      int64
	last_checked_at  time.Time
	last_error_code  string
	last_error       string
	failed_version   string
	failed_at        time.Time

	silence      sync.Mutex
	silent_since time.Time // zero while the control plane answers
	last_early   time.Time
	early        atomic.Bool // Run checks at its next turn
}

// Control_plane_answered hears whether the control plane answered a
// request at all. A silence of silence_before_early_check brings the next
// check forward, so a signed list naming where it moved is fetched soon.
func (u *Updater) Control_plane_answered(ok bool) {
	u.silence.Lock()
	defer u.silence.Unlock()
	now := u.config.Now()
	switch {
	case ok:
		u.silent_since = time.Time{}
	case u.silent_since.IsZero():
		u.silent_since = now
	case now.Sub(u.silent_since) >= silence_before_early_check &&
		(u.last_early.IsZero() || now.Sub(u.last_early) >= early_check_gap):
		u.last_early = now
		u.early.Store(true)
	}
}

// Err_not_a_release is a build whose own version cannot be compared.
var Err_not_a_release = errors.New("update: this build carries no release version, so it does not update itself")

// Err_no_staged_update is returned by Apply_now when no newer release is staged.
var Err_no_staged_update = errors.New("update: no staged update is ready to apply")

// A version that failed its swap is tried again after a while rather than
// never: the failure may have been the machine's -- an antivirus lock, a
// slow first start -- and not the build's.
const (
	failed_retry_after         = 24 * time.Hour
	failed_retry_below_minimum = time.Hour
)

// New builds an Updater. A build without a release version is not an
// error: the Updater is built disabled and says so once when run.
func New(config Config) (*Updater, error) {
	if config.Dir == "" || config.Apply == nil || config.Idle == nil {
		return nil, errors.New("update: Dir, Apply and Idle are required")
	}
	if config.Http_client == nil {
		// No overall Timeout: a thirty-megabyte setup over a bad link may
		// legitimately take long. Each phase that can stall forever is
		// bounded instead, and every request carries its own deadline.
		dialer := &net.Dialer{Timeout: 15 * time.Second}
		config.Http_client = &http.Client{Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           dialer.DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
		}}
	}
	if config.Logger == nil {
		config.Logger = slog.New(slog.DiscardHandler)
	}
	if config.Now == nil {
		config.Now = time.Now
	}
	defaults := []struct {
		field *time.Duration
		value time.Duration
	}{
		{&config.Check_interval, 6 * time.Hour},
		{&config.Retry_interval, 30 * time.Minute},
		{&config.First_delay, 2 * time.Minute},
		{&config.Apply_poll, time.Minute},
		{&config.Request_timeout, 30 * time.Second},
		{&config.Download_timeout, 30 * time.Minute},
		{&config.Stall_timeout, time.Minute},
		{&config.Swap_grace, 10 * time.Minute},
	}
	for _, d := range defaults {
		if *d.field == 0 {
			*d.field = d.value
		}
	}
	current, ok := Parse_version(config.Current_version)
	u := &Updater{
		config:      config,
		current:     current,
		enabled:     ok,
		logger:      config.Logger,
		phase:       Phase_disabled,
		auto_update: true,
	}
	if ok {
		u.phase = Phase_idle
		if state, err := Load_state(config.Dir, config.Logger); err == nil {
			u.sync_from_state_locked(state)
		}
	}
	return u, nil
}

func (u *Updater) sync_from_state_locked(state State) {
	u.auto_update = !state.Auto_update_disabled
	if !state.Last_checked_at.IsZero() {
		u.last_checked_at = state.Last_checked_at
	}
	u.failed_version = state.Failed_version
	u.failed_at = state.Failed_at
	u.staged = nil
	if state.Staged != nil {
		if v, ok := Parse_version(state.Staged.Version); ok && u.current.Less(v) {
			cp := *state.Staged
			u.staged = &cp
			if !cp.Launched_at.IsZero() && u.config.Now().Sub(cp.Launched_at) < Swap_window {
				u.phase = Phase_applying
				return
			}
			u.phase = Phase_ready
			return
		}
	}
	if u.phase == Phase_ready || u.phase == Phase_applying {
		u.phase = Phase_idle
	}
}

func (u *Updater) snapshot_locked() Snapshot {
	snap := Snapshot{
		Enabled:          u.enabled,
		Auto_update:      u.auto_update,
		Phase:            u.phase,
		Current_version:  u.config.Current_version,
		Latest_version:   u.latest_version,
		Downloaded_bytes: u.downloaded_bytes,
		Total_bytes:      u.total_bytes,
		Last_error_code:  u.last_error_code,
		Last_error:       u.last_error,
		Failed_version:   u.failed_version,
	}
	if !u.last_checked_at.IsZero() {
		t := u.last_checked_at
		snap.Last_checked_at = &t
	}
	if !u.failed_at.IsZero() {
		t := u.failed_at
		snap.Failed_at = &t
	}
	if u.staged != nil {
		snap.Staged_version = u.staged.Version
		snap.Staged_urgent = u.staged.Urgent
		snap.Staged_size = u.staged.Size
		if !u.staged.Released_at.IsZero() {
			t := u.staged.Released_at
			snap.Staged_released = &t
		}
		if snap.Phase == Phase_applying && !u.staged.Launched_at.IsZero() && u.config.Now().Sub(u.staged.Launched_at) >= Swap_window {
			snap.Phase = Phase_ready
		}
	}
	return snap
}

// Status returns the current observable snapshot without blocking on disk or network I/O.
func (u *Updater) Status() Snapshot {
	u.status_mu.RLock()
	defer u.status_mu.RUnlock()
	return u.snapshot_locked()
}

// Auto_update reports whether background checks and automatic swaps are enabled.
func (u *Updater) Auto_update() bool {
	u.status_mu.RLock()
	defer u.status_mu.RUnlock()
	return u.auto_update
}

func (u *Updater) notify(snap Snapshot) {
	if u.config.On_change != nil {
		u.config.On_change(snap)
	}
}

// Set_auto_update persists whether updates are checked and applied automatically.
func (u *Updater) Set_auto_update(enabled bool) (Snapshot, error) {
	if !u.enabled {
		return u.Status(), Err_not_a_release
	}
	u.op_mu.Lock()
	defer u.op_mu.Unlock()

	state, err := Load_state(u.config.Dir, u.logger)
	if err != nil {
		return u.Status(), fmt.Errorf("update: reading the update state: %w", err)
	}
	state.Auto_update_disabled = !enabled
	if err := Save_state(u.config.Dir, state); err != nil {
		return u.Status(), fmt.Errorf("update: saving the update state: %w", err)
	}
	u.status_mu.Lock()
	u.auto_update = enabled
	snap := u.snapshot_locked()
	u.status_mu.Unlock()
	u.notify(snap)
	return snap, nil
}

// channels lists where to look. The fallback is last: it is the one a
// censor knows about in advance, being in every copy of the binary.
// A mirror that is also the fallback is asked once.
func (u *Updater) channels(state State) []Channel {
	var list []Channel
	add := func(c Channel) {
		for _, have := range list {
			if have.Name == c.Name {
				return
			}
		}
		list = append(list, c)
	}
	if u.config.Control_planes != nil {
		for i, base := range u.config.Control_planes() {
			add(Control_plane_channel(base, i+1))
		}
	}
	for _, m := range state.Mirrors {
		if mirror_ok(m) == nil {
			add(channel_for(m))
		}
	}
	if u.config.Fallback != "" {
		add(channel_for(u.config.Fallback))
	}
	return list
}

// download_order is where the setup with sha256 is fetched from: first a
// channel whose bandwidth is free -- a code host's releases -- whose
// manifest named this very setup in the same check, since answering is
// the evidence it is reachable from here (the same version is not enough:
// a version signed again over a new build would send tens of megabytes
// down to be refused); then the channel that served the chosen manifest;
// then the rest. A code host that did not answer is still tried, among
// the rest: one failed fetch is not proof the next one fails too. The
// setup is checked against the manifest, so where it comes from does not
// matter for trust.
func (u *Updater) download_order(state State, served_by Channel, sha256 string, served map[string]string) []Channel {
	all := u.channels(state)
	var order []Channel
	add := func(c Channel) {
		for _, have := range order {
			if have.Name == c.Name {
				return
			}
		}
		order = append(order, c)
	}
	for _, c := range all {
		if c.prefer && served[c.Name] == sha256 {
			add(c)
		}
	}
	add(served_by)
	for _, c := range all {
		add(c)
	}
	return order
}

// Check looks for a newer release and stages it. It reports whether one
// is now staged.
//
// Every channel is asked and the newest verified manifest wins, rather
// than the first one that verifies: an old manifest is still validly
// signed, and whoever sits on the first channel could otherwise replay it
// to freeze this installation, or to steer it to a release with a known
// flaw. For the same reason a manifest older than the newest this
// installation has ever verified is ignored outright.
func (u *Updater) Check(ctx context.Context) (bool, error) {
	return u.check(ctx, false)
}

// Start_check starts a manual update check in the background using ctx, or
// returns the current snapshot immediately if a check, download, or swap is
// already in progress.
func (u *Updater) Start_check(ctx context.Context) (Snapshot, error) {
	if !u.enabled {
		return u.Status(), Err_not_a_release
	}
	u.status_mu.Lock()
	cur := u.snapshot_locked()
	if cur.Phase == Phase_checking || cur.Phase == Phase_downloading || cur.Phase == Phase_applying {
		u.status_mu.Unlock()
		return cur, nil
	}
	u.phase = Phase_checking
	u.last_error_code = ""
	u.last_error = ""
	u.downloaded_bytes = 0
	u.total_bytes = 0
	snap := u.snapshot_locked()
	u.status_mu.Unlock()
	u.notify(snap)
	go func() { _, _ = u.check(ctx, true) }()
	return snap, nil
}

func (u *Updater) check(ctx context.Context, manual bool) (bool, error) {
	if !u.enabled {
		return false, Err_not_a_release
	}
	u.op_mu.Lock()
	defer u.op_mu.Unlock()

	u.status_mu.Lock()
	u.phase = Phase_checking
	u.last_error_code = ""
	u.last_error = ""
	u.downloaded_bytes = 0
	u.total_bytes = 0
	snap := u.snapshot_locked()
	u.status_mu.Unlock()
	u.notify(snap)

	state, err := Load_state(u.config.Dir, u.logger)
	if err != nil {
		err = fmt.Errorf("update: reading the update state: %w", err)
		u.finish_check_error(err)
		return false, err
	}
	// The floor is never below this build: a manifest older than what is
	// running is a replay even on a fresh installation that has verified
	// nothing yet.
	highest, _ := Parse_version(state.Highest_version)
	if highest.Less(u.current) {
		highest = u.current
	}

	var best *Manifest
	var best_channel Channel
	var failures []error
	served := map[string]string{} // channel name -> the sha256 of the setup its manifest names
	for _, channel := range u.channels(state) {
		manifest, err := u.fetch_manifest(ctx, channel)
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", channel.Name, err))
			continue
		}
		served[channel.Name] = manifest.Setup.Sha256
		v, _ := Parse_version(manifest.Version)
		if v.Less(highest) {
			failures = append(failures, fmt.Errorf("%s: serves %s, older than what this installation has seen", channel.Name, manifest.Version))
			continue
		}
		if best == nil {
			best, best_channel = &manifest, channel
			continue
		}
		// The same version from two channels: the later-released manifest
		// wins, so a stale copy cannot pin an old mirror list.
		if b, _ := Parse_version(best.Version); b.Less(v) || (b == v && best.Released_at.Before(manifest.Released_at)) {
			best, best_channel = &manifest, channel
		}
	}
	if best == nil {
		if len(failures) == 0 {
			err = errors.New("update: no channel is configured")
		} else {
			err = fmt.Errorf("update: no channel served a usable manifest: %w", errors.Join(failures...))
		}
		u.status_mu.Lock()
		u.sync_from_state_locked(state)
		u.last_checked_at = u.config.Now()
		u.last_error_code, u.last_error = sanitize_error(err)
		if u.staged == nil {
			u.phase = Phase_error
		}
		snap = u.snapshot_locked()
		u.status_mu.Unlock()
		u.notify(snap)
		return false, err
	}

	// The newest verified manifest refreshes the mirror list whether or
	// not it is newer than this build: that is how a replaced mirror
	// reaches installations that are already up to date.
	state.Highest_version = best.Version
	state.Mirrors = best.Mirrors
	state.Last_checked_at = u.config.Now()
	if u.config.Offer_control_planes_with_pins != nil {
		u.config.Offer_control_planes_with_pins(best.Control_planes, best.Control_plane_pins, best.Released_at)
	} else if u.config.Offer_control_planes != nil {
		u.config.Offer_control_planes(best.Control_planes, best.Released_at)
	}
	staged, err := u.stage(ctx, &state, *best, u.download_order(state, best_channel, best.Setup.Sha256, served), manual)
	if serr := Save_state(u.config.Dir, state); serr != nil && err == nil {
		err = serr
	}

	u.status_mu.Lock()
	u.sync_from_state_locked(state)
	u.latest_version = best.Version
	u.last_checked_at = state.Last_checked_at
	u.downloaded_bytes = 0
	u.total_bytes = 0
	if err != nil {
		u.last_error_code, u.last_error = sanitize_error(err)
		if u.staged == nil {
			u.phase = Phase_error
		}
	} else {
		u.last_error_code = ""
		u.last_error = ""
		if u.staged == nil {
			u.phase = Phase_idle
		}
	}
	snap = u.snapshot_locked()
	u.status_mu.Unlock()
	u.notify(snap)
	return staged, err
}

func (u *Updater) finish_check_error(err error) {
	u.status_mu.Lock()
	u.last_checked_at = u.config.Now()
	u.last_error_code, u.last_error = sanitize_error(err)
	if u.staged == nil {
		u.phase = Phase_error
	} else {
		u.phase = Phase_ready
	}
	snap := u.snapshot_locked()
	u.status_mu.Unlock()
	u.notify(snap)
}

func (u *Updater) client_for(channel Channel) *http.Client {
	if !channel.is_control_plane || u.config.Control_plane_pins == nil {
		return u.config.Http_client
	}
	pins := u.config.Control_plane_pins()
	if len(pins) == 0 {
		return u.config.Http_client
	}
	base, ok := u.config.Http_client.Transport.(*http.Transport)
	if !ok {
		return u.config.Http_client
	}
	cloned := base.Clone()
	cloned.TLSClientConfig = control_address.TLS_config(pins, u.config.Now)
	out := *u.config.Http_client
	out.Transport = cloned
	return &out
}

func (u *Updater) fetch_manifest(ctx context.Context, channel Channel) (Manifest, error) {
	ctx, cancel := context.WithTimeout(ctx, u.config.Request_timeout)
	defer cancel()
	client := u.client_for(channel)
	raw, err := get(ctx, client, channel.manifest, Max_manifest_bytes)
	if err != nil {
		return Manifest{}, fmt.Errorf("manifest: %w", err)
	}
	signature, err := get(ctx, client, channel.signature, 1024)
	if err != nil {
		return Manifest{}, fmt.Errorf("signature: %w", err)
	}
	if err := Verify(raw, signature, u.config.Keys); err != nil {
		return Manifest{}, err
	}
	return Parse(raw)
}

// stage downloads the release if it is newer than this build, newer than
// or the same as anything already staged, and not a recent failure,
// trying channels in order.
func (u *Updater) stage(ctx context.Context, state *State, manifest Manifest, channels []Channel, manual bool) (bool, error) {
	latest, _ := Parse_version(manifest.Version)
	if !u.current.Less(latest) {
		return false, nil
	}
	below_minimum := false
	if minimum, ok := Parse_version(manifest.Minimum_version); ok && u.current.Less(minimum) {
		below_minimum = true
	}
	if !manual {
		if failed, ok := Parse_version(state.Failed_version); ok && failed == latest {
			wait := failed_retry_after
			if below_minimum {
				wait = failed_retry_below_minimum
			}
			if u.config.Now().Sub(state.Failed_at) < wait {
				return false, nil
			}
		}
	}
	urgent := manifest.Urgent || below_minimum

	if s := state.Staged; s != nil {
		staged_version, _ := Parse_version(s.Version)
		if latest.Less(staged_version) {
			return true, nil // never replace a staged release with an older one
		}
		if staged_version == latest && s.Sha256 == manifest.Setup.Sha256 {
			if sum, err := File_sha256(s.Path); err == nil && sum == s.Sha256 {
				s.Urgent = urgent
				s.Released_at = manifest.Released_at
				s.Size = manifest.Setup.Size
				return true, nil
			}
		}
	}

	u.status_mu.Lock()
	u.phase = Phase_downloading
	u.latest_version = manifest.Version
	u.downloaded_bytes = 0
	u.total_bytes = manifest.Setup.Size
	snap := u.snapshot_locked()
	u.status_mu.Unlock()
	u.notify(snap)

	var last_notify time.Time
	on_progress := func(downloaded, total int64) {
		u.status_mu.Lock()
		u.downloaded_bytes = downloaded
		u.total_bytes = total
		snap := u.snapshot_locked()
		u.status_mu.Unlock()
		now := time.Now()
		if downloaded == total || last_notify.IsZero() || now.Sub(last_notify) >= 250*time.Millisecond {
			last_notify = now
			u.notify(snap)
		}
	}

	path := filepath.Join(u.config.Dir, manifest.Setup.File)
	var failures []error
	for _, channel := range channels {
		dctx, cancel := context.WithTimeout(ctx, u.config.Download_timeout)
		err := download(dctx, u.client_for(channel), channel.artifact(manifest.Version, manifest.Setup.File), manifest.Setup, path, u.config.Stall_timeout, on_progress)
		cancel()
		if err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", channel.Name, err))
			continue
		}
		if old := state.Staged; old != nil && old.Path != path {
			os.Remove(old.Path)
		}
		state.Staged = &Staged{
			Version:     manifest.Version,
			Path:        path,
			Sha256:      manifest.Setup.Sha256,
			Urgent:      urgent,
			Released_at: manifest.Released_at,
			Size:        manifest.Setup.Size,
		}
		u.logger.Info("update staged", "version", manifest.Version, "urgent", urgent, "from", channel.Name)
		return true, nil
	}
	return false, fmt.Errorf("update: downloading %s: %w", manifest.Setup.File, errors.Join(failures...))
}

// Has_staged reports whether a staged release newer than this build is
// waiting -- what the service asks at start, before deciding whether to
// connect.
func (u *Updater) Has_staged() bool {
	if !u.enabled {
		return false
	}
	state, err := Load_state(u.config.Dir, u.logger)
	if err != nil || state.Staged == nil {
		return false
	}
	v, ok := Parse_version(state.Staged.Version)
	return ok && u.current.Less(v)
}

// Maybe_apply applies a staged update if auto-update is enabled and it is
// urgent or nothing is carrying traffic, after checking the file is still
// the one verified. It reports whether the swap was launched.
func (u *Updater) Maybe_apply() (bool, error) {
	if !u.enabled {
		return false, nil
	}
	u.op_mu.Lock()
	defer u.op_mu.Unlock()
	launched, _, err := u.apply(false)
	return launched, err
}

// Apply_now launches the swap for a staged update immediately, regardless of
// Auto_update or Idle, because the user asked for it explicitly.
func (u *Updater) Apply_now() (Snapshot, error) {
	if !u.enabled {
		return u.Status(), Err_not_a_release
	}
	u.op_mu.Lock()
	defer u.op_mu.Unlock()
	_, snap, err := u.apply(true)
	return snap, err
}

func (u *Updater) apply(force bool) (bool, Snapshot, error) {
	state, err := Load_state(u.config.Dir, u.logger)
	if err != nil {
		return false, u.Status(), fmt.Errorf("update: reading the update state: %w", err)
	}
	if state.Staged == nil {
		u.status_mu.Lock()
		u.sync_from_state_locked(state)
		snap := u.snapshot_locked()
		u.status_mu.Unlock()
		if force {
			return false, snap, Err_no_staged_update
		}
		return false, snap, nil
	}
	staged := *state.Staged
	if v, ok := Parse_version(staged.Version); !ok || !u.current.Less(v) {
		// This build is that version or newer: the swap that staged it has
		// finished, or something else installed past it.
		os.Remove(staged.Path)
		state.Staged = nil
		serr := Save_state(u.config.Dir, state)
		u.status_mu.Lock()
		u.sync_from_state_locked(state)
		u.last_error_code = ""
		u.last_error = ""
		snap := u.snapshot_locked()
		u.status_mu.Unlock()
		u.notify(snap)
		if force && serr == nil {
			return false, snap, Err_no_staged_update
		}
		return false, snap, serr
	}
	if !staged.Launched_at.IsZero() && u.config.Now().Sub(staged.Launched_at) < Swap_window {
		u.status_mu.Lock()
		u.sync_from_state_locked(state)
		snap := u.snapshot_locked()
		u.status_mu.Unlock()
		return false, snap, nil // a swap for it may still be running
	}
	if !force {
		if state.Auto_update_disabled {
			return false, u.Status(), nil
		}
		if !staged.Urgent && !u.config.Idle() {
			return false, u.Status(), nil
		}
	}
	if sum, err := File_sha256(staged.Path); err != nil || sum != staged.Sha256 {
		// Changed or gone since it was verified: forget it and let the
		// next check fetch it again.
		os.Remove(staged.Path)
		state.Staged = nil
		Save_state(u.config.Dir, state)
		err = fmt.Errorf("update: the staged setup no longer matches what was verified")
		u.status_mu.Lock()
		u.sync_from_state_locked(state)
		u.last_error_code, u.last_error = sanitize_error(err)
		u.phase = Phase_error
		snap := u.snapshot_locked()
		u.status_mu.Unlock()
		u.notify(snap)
		return false, snap, err
	}
	// The launch is recorded before it happens: a swap launched without
	// the mark could be launched again over itself.
	state.Staged.Launched_at = u.config.Now()
	if err := Save_state(u.config.Dir, state); err != nil {
		return false, u.Status(), fmt.Errorf("update: recording the launch: %w", err)
	}
	u.logger.Info("applying update", "version", staged.Version, "urgent", staged.Urgent)
	if err := u.config.Apply(staged); err != nil {
		state.Staged.Launched_at = time.Time{}
		Save_state(u.config.Dir, state)
		err = fmt.Errorf("update: launching the swap: %w", err)
		u.status_mu.Lock()
		u.sync_from_state_locked(state)
		u.last_error_code, u.last_error = sanitize_error(err)
		snap := u.snapshot_locked()
		u.status_mu.Unlock()
		u.notify(snap)
		return false, snap, err
	}
	u.status_mu.Lock()
	u.sync_from_state_locked(state)
	u.phase = Phase_applying
	u.last_error_code = ""
	u.last_error = ""
	snap := u.snapshot_locked()
	u.status_mu.Unlock()
	u.notify(snap)
	return true, snap, nil
}

// Run checks after First_delay and then every Check_interval (every
// Retry_interval after a failure, which once a tunnel is up also means
// "through the tunnel"), and applies a staged update as soon as it may.
// After launching a swap it waits Swap_grace for the swap to stop this
// service; if it is still running then, the swap failed early, and the
// loop carries on.
func (u *Updater) Run(ctx context.Context) {
	if !u.enabled {
		u.logger.Info("updates are off", "reason", Err_not_a_release.Error())
		return
	}
	next_check := u.config.Now().Add(u.config.First_delay)
	poll := time.NewTicker(u.config.Apply_poll)
	defer poll.Stop()
	for {
		if u.Auto_update() || u.Has_staged() {
			launched, err := u.Maybe_apply()
			if err != nil {
				u.logger.Warn("update not applied", "err", err)
			}
			if launched {
				if !sleep(ctx, u.config.Swap_grace) {
					return
				}
				u.logger.Warn("the update swap did not stop the service; carrying on")
				continue
			}
		}
		if u.Auto_update() {
			if u.early.Swap(false) {
				u.logger.Info("the control plane has been silent; checking for a signed address early")
				next_check = u.config.Now()
			}
			if !u.config.Now().Before(next_check) {
				if _, err := u.Check(ctx); err != nil {
					u.logger.Warn("update check failed", "err", err)
					next_check = u.config.Now().Add(u.config.Retry_interval)
				} else {
					next_check = u.config.Now().Add(u.config.Check_interval)
				}
				continue
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-poll.C:
		}
	}
}

var (
	url_pattern  = regexp.MustCompile(`https?://[^\s"']+`)
	ipv4_pattern = regexp.MustCompile(`\b(?:\d{1,3}\.){3}\d{1,3}\b`)
	ipv6_pattern = regexp.MustCompile(`[0-9A-Fa-f:]*:[0-9A-Fa-f:]*`)
)

func sanitize_error(err error) (string, string) {
	if err == nil {
		return "", ""
	}
	msg := err.Error()
	var code string
	switch {
	case strings.Contains(msg, "no channel is configured"):
		code = "no_channels"
	case errors.Is(err, Err_bad_signature) || strings.Contains(msg, "no longer matches what was verified") || strings.Contains(msg, "sha256 does not match"):
		code = "verify_failed"
	case strings.Contains(msg, "update: downloading "):
		code = "download_failed"
	case strings.Contains(msg, "update: launching the swap:"):
		code = "apply_failed"
	case strings.Contains(msg, "update: reading the update state:") || strings.Contains(msg, "update: saving the update state:") || strings.Contains(msg, "update: recording the launch:"):
		code = "state_error"
	default:
		code = "check_failed"
	}
	return code, strip_addresses(msg)
}

func strip_addresses(s string) string {
	s = url_pattern.ReplaceAllString(s, "…")
	s = ipv4_pattern.ReplaceAllString(s, "…")
	var out strings.Builder
	last := 0
	for _, m := range ipv6_pattern.FindAllStringIndex(s, -1) {
		start, end := m[0], m[1]
		if start > 0 && is_word_byte(s[start-1]) || end < len(s) && is_word_byte(s[end]) {
			continue
		}
		if ip, err := netip.ParseAddr(s[start:end]); err != nil || !ip.Is6() {
			continue
		}
		out.WriteString(s[last:start])
		out.WriteString("…")
		last = end
	}
	out.WriteString(s[last:])
	return out.String()
}

func is_word_byte(b byte) bool {
	return b == '_' || '0' <= b && b <= '9' || 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z'
}

func sleep(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
