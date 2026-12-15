// Command techo5-eq is a TECHO5 add-on that adds three midrange peaking EQ bands (Low mid 500 Hz,
// Mid 1.2 kHz, High mid 3 kHz) on top of the device's Bass and Treble shelves using the sound.tone
// capability (sound1). Controls are exposed as three Home Assistant number entities and, on devices
// with a screen (Echo Shows and Echo Spot), as an on-device page under the Add-ons tab.
//
// Idea and band design: gitze (HuskerMinion/techo5#927).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
)

const (
	minGainDB = -6
	maxGainDB = 6

	// bandQ is 1.5 (about 0.95 octaves wide). The three center frequencies (500, 1200, 3000 Hz) sit
	// 1.26 and 1.32 octaves apart. At Q = 1.0 (~1.4 octaves wide), neighboring filter skirts overlap
	// heavily and pile up past sound1's +6 dB combined-boost ceiling (+7.0 dB at +5/+5/+5 and
	// +8.4 dB at +6/+6/+6 at 1200 Hz). Q = 1.5 keeps each band broad and musical while separating
	// adjacent skirts so even +5/+5/+5 sums to 5.99 dB without hitting the ceiling.
	bandQ = 1.5

	envStateDir   = "TECHO5_ADDON_STATE"
	stateFileName = "eq.json"
	saveDebounce  = 2 * time.Second
	opTimeout     = 5 * time.Second
	// toneRetryDelay is how long after a rate_limited tone.set or tone.clear the add-on tries once
	// more with the current bands; tone.set refills one call every 250 ms, so one is free by then.
	toneRetryDelay = 300 * time.Millisecond

	blockValues = "values"
	btnFlat     = "flat"
)

type bandSpec struct {
	id     string
	label  string
	short  string
	freqHz float64
}

var bandSpecs = [3]bandSpec{
	{id: "low_mid", label: "Low mid (500 Hz)", short: "500 Hz", freqHz: 500},
	{id: "mid", label: "Mid (1.2 kHz)", short: "1.2 kHz", freqHz: 1200},
	{id: "high_mid", label: "High mid (3 kHz)", short: "3 kHz", freqHz: 3000},
}

// Bands holds the three midrange EQ gains in whole dB, each within [minGainDB, maxGainDB].
type Bands struct {
	LowMid  int `json:"low_mid"`
	Mid     int `json:"mid"`
	HighMid int `json:"high_mid"`
}

// IsFlat reports whether all three bands are at 0 dB.
func (b Bands) IsFlat() bool {
	return b.LowMid == 0 && b.Mid == 0 && b.HighMid == 0
}

// Clamped returns a copy of b with every band held to [minGainDB, maxGainDB].
func (b Bands) Clamped() Bands {
	return Bands{
		LowMid:  max(minGainDB, min(maxGainDB, b.LowMid)),
		Mid:     max(minGainDB, min(maxGainDB, b.Mid)),
		HighMid: max(minGainDB, min(maxGainDB, b.HighMid)),
	}
}

// Values returns the three band gains in bandSpecs order.
func (b Bands) Values() [3]int {
	return [3]int{b.LowMid, b.Mid, b.HighMid}
}

// Get returns the current gain for entity/block id and whether id names one of the three bands.
func (b Bands) Get(id string) (int, bool) {
	switch id {
	case "low_mid":
		return b.LowMid, true
	case "mid":
		return b.Mid, true
	case "high_mid":
		return b.HighMid, true
	default:
		return 0, false
	}
}

// Set returns a copy of b with band id set to v (clamped), and whether id names one of the bands.
func (b Bands) Set(id string, v int) (Bands, bool) {
	v = max(minGainDB, min(maxGainDB, v))
	switch id {
	case "low_mid":
		b.LowMid = v
	case "mid":
		b.Mid = v
	case "high_mid":
		b.HighMid = v
	default:
		return b, false
	}
	return b, true
}

func bandIndex(id string) int {
	for i, spec := range bandSpecs {
		if spec.id == id {
			return i
		}
	}
	return -1
}

// clampDB rounds v to the nearest 1 dB step and clamps it to [minGainDB, maxGainDB].
// NaN maps to 0 so invalid external input never poisons filter math.
func clampDB(v float64) int {
	switch {
	case math.IsNaN(v):
		return 0
	case math.IsInf(v, 1):
		return maxGainDB
	case math.IsInf(v, -1):
		return minGainDB
	}
	return max(minGainDB, min(maxGainDB, int(math.Round(v))))
}

// buildFilters builds the peaking filters for tone.set. Zero-gain bands are left out so the speaker
// skips unnecessary biquads; an all-zero Bands returns nil so the caller calls tone.clear instead.
//
// When multiple bands are boosted all the way to +6 dB, their skirts still add slightly past
// sound1's +6 dB combined-boost ceiling. Rather than letting tone.set fail with bad_request and
// leaving the audio stuck on the old EQ, we step down the positive band nearest the peak frequency
// in 0.5 dB steps (sound1's native resolution) until ValidToneFilters accepts the list.
func buildFilters(b Bands) []addonapi.ToneFilter {
	b = b.Clamped()
	vals := b.Values()
	var filters []addonapi.ToneFilter
	for i, spec := range bandSpecs {
		if vals[i] == 0 {
			continue
		}
		filters = append(filters, addonapi.ToneFilter{
			FreqHz: spec.freqHz,
			GainDB: float64(vals[i]),
			Q:      bandQ,
		})
	}
	if len(filters) == 0 {
		return nil
	}
	for addonapi.ValidToneFilters(filters) != nil {
		_, at := addonapi.ToneBoost(filters)
		best := -1
		bestDist := math.Inf(1)
		for i, f := range filters {
			if f.GainDB <= 0 {
				continue
			}
			// Compare in log-frequency so octaves above and below the peak weigh equally.
			dist := math.Abs(math.Log(f.FreqHz / at))
			if dist < bestDist {
				bestDist = dist
				best = i
			}
		}
		if best < 0 {
			break
		}
		filters[best].GainDB -= addonapi.ToneGainStepDB
	}
	return filters
}

func formatDB(v int) string {
	if v > 0 {
		return fmt.Sprintf("+%d dB", v)
	}
	return fmt.Sprintf("%d dB", v)
}

func valuesSummary(b Bands) string {
	if b.IsFlat() {
		return "Flat — all bands 0 dB"
	}
	vals := b.Values()
	return fmt.Sprintf("%s %s · %s %s · %s %s",
		bandSpecs[0].short, formatDB(vals[0]),
		bandSpecs[1].short, formatDB(vals[1]),
		bandSpecs[2].short, formatDB(vals[2]),
	)
}

func valuesBlock(b Bands) addonapi.Block {
	blk := addonapi.Text(valuesSummary(b))
	blk.ID = blockValues
	blk.Size = addonapi.SizeSmall
	blk.Align = "center"
	blk.MaxLines = 2
	return blk
}

func stepperBlock(spec bandSpec, val int) addonapi.Block {
	return addonapi.Stepper(spec.id, spec.label, float64(val), minGainDB, maxGainDB, 1, "dB")
}

// buildPage creates the add-on's page scene for Shows and the Spot: a live summary of the three
// values, one stepper per band, and a centered Flat button to zero all three at once.
func buildPage(b Bands) addonapi.Block {
	b = b.Clamped()
	vals := b.Values()
	left := addonapi.Spacer()
	left.Weight = 1
	right := addonapi.Spacer()
	right.Weight = 1
	flatRow := addonapi.Row(
		left,
		addonapi.Button(btnFlat, "Flat", "mdi:restore"),
		right,
	)
	root := addonapi.Column(
		valuesBlock(b),
		stepperBlock(bandSpecs[0], vals[0]),
		stepperBlock(bandSpecs[1], vals[1]),
		stepperBlock(bandSpecs[2], vals[2]),
		flatRow,
	)
	// Small spacing keeps all five rows within the Spot's round screen without scrolling.
	root.Spacing = "small"
	return root
}

// loadState reads the persisted EQ values from path. A missing file returns flat bands with no
// error so a fresh install does not write to flash until the listener changes a band.
func loadState(path string) (Bands, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Bands{}, nil
		}
		return Bands{}, err
	}
	var b Bands
	if err := json.Unmarshal(data, &b); err != nil {
		return Bands{}, err
	}
	return b.Clamped(), nil
}

// saveState writes b atomically to path via a temp file and rename in the same directory so a
// sudden power loss never leaves a half-written JSON file behind.
func saveState(path string, b Bands) error {
	b = b.Clamped()
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// clock and timer abstract time so unit tests can verify the save debounce deterministically.
type clock interface {
	Now() time.Time
	NewTimer(d time.Duration) timer
}

type timer interface {
	C() <-chan time.Time
	Reset(d time.Duration) bool
	Stop() bool
}

type realClock struct{}

func (realClock) Now() time.Time                 { return time.Now() }
func (realClock) NewTimer(d time.Duration) timer { return realTimer{time.NewTimer(d)} }

type realTimer struct{ *time.Timer }

func (t realTimer) C() <-chan time.Time { return t.Timer.C }

// debouncedSaver collapses rapid slider taps into a single flash write after delay of quiet, and
// skips writing altogether if the values return to what is already on disk before the timer fires.
type debouncedSaver struct {
	clk     clock
	delay   time.Duration
	writeFn func(Bands) error

	saved   Bands
	pending Bands
	dirty   bool
	t       timer
}

func newDebouncedSaver(clk clock, delay time.Duration, initial Bands, writeFn func(Bands) error) *debouncedSaver {
	initial = initial.Clamped()
	return &debouncedSaver{
		clk:     clk,
		delay:   delay,
		writeFn: writeFn,
		saved:   initial,
		pending: initial,
	}
}

// Mark records the latest EQ state and arms or resets the debounce timer.
func (s *debouncedSaver) Mark(b Bands) {
	b = b.Clamped()
	s.pending = b
	if b == s.saved {
		s.dirty = false
		if s.t != nil {
			s.t.Stop()
			s.t = nil
		}
		return
	}
	s.dirty = true
	if s.t == nil {
		s.t = s.clk.NewTimer(s.delay)
	} else {
		s.t.Reset(s.delay)
	}
}

// C returns the active debounce timer channel, or nil when no write is pending.
func (s *debouncedSaver) C() <-chan time.Time {
	if s.t == nil {
		return nil
	}
	return s.t.C()
}

// Flush writes any pending change immediately and cancels the timer.
func (s *debouncedSaver) Flush() error {
	if s.t != nil {
		s.t.Stop()
		s.t = nil
	}
	if !s.dirty {
		return nil
	}
	if s.pending == s.saved {
		s.dirty = false
		return nil
	}
	if err := s.writeFn(s.pending); err != nil {
		return err
	}
	s.saved = s.pending
	s.dirty = false
	return nil
}

// deviceAPI is the subset of *addonapi.Client used by controller, extracted for unit testing.
type deviceAPI interface {
	SetTone(ctx context.Context, filters []addonapi.ToneFilter) error
	ClearTone(ctx context.Context) error
	SetEntity(ctx context.Context, id string, state any) error
	SetScene(ctx context.Context, on string, root addonapi.Block) error
	PatchScene(ctx context.Context, on, id string, with addonapi.Block) error
	CloseScreen(ctx context.Context) error
}

var _ deviceAPI = (*addonapi.Client)(nil)

type controller struct {
	api       deviceAPI
	saver     *debouncedSaver
	bands     Bands
	hasScreen bool

	// retry is the one pending re-apply after the daemon refused tone.set or tone.clear for its
	// rate limit, or nil when none is due.
	retry timer
}

func newController(api deviceAPI, saver *debouncedSaver, initial Bands) *controller {
	return &controller{
		api:   api,
		saver: saver,
		bands: initial.Clamped(),
	}
}

// retryC returns the pending tone retry's channel, or nil when no retry is due.
func (c *controller) retryC() <-chan time.Time {
	if c.retry == nil {
		return nil
	}
	return c.retry.C()
}

// scheduleRetry arms one retry of the current bands; further refusals while it is pending
// do not add more.
func (c *controller) scheduleRetry() {
	if c.retry == nil {
		c.retry = c.saver.clk.NewTimer(toneRetryDelay)
	}
}

func (c *controller) cancelRetry() {
	if c.retry != nil {
		c.retry.Stop()
		c.retry = nil
	}
}

// retryTone applies the bands as they are now, after a rate-limit refusal; a new refusal arms
// one more retry.
func (c *controller) retryTone(ctx context.Context) {
	c.retry = nil
	if err := c.applyTone(ctx); err != nil {
		log.Printf("%v", err)
	}
}

// init pushes the loaded EQ state to the audio path, Home Assistant entities, and (when available)
// the device screen.
func (c *controller) init(ctx context.Context) error {
	if err := c.applyTone(ctx); err != nil {
		return err
	}
	vals := c.bands.Values()
	for i, spec := range bandSpecs {
		if err := c.api.SetEntity(ctx, spec.id, float64(vals[i])); err != nil {
			return fmt.Errorf("entity.set %s: %w", spec.id, err)
		}
	}
	err := c.api.SetScene(ctx, addonapi.OnPage, buildPage(c.bands))
	switch {
	case err == nil:
		c.hasScreen = true
	case addonapi.CodeOf(err) == addonapi.CodeUnavailable || addonapi.CodeOf(err) == addonapi.CodeDenied:
		// Echo Dots have no screen and answer scene.set with unavailable; keep running headless
		// with Home Assistant entities and sound.tone.
		c.hasScreen = false
		log.Printf("screen unavailable (%v); running with Home Assistant entities only", err)
	default:
		return fmt.Errorf("scene.set: %w", err)
	}
	return nil
}

func (c *controller) applyTone(ctx context.Context) error {
	filters := buildFilters(c.bands)
	op := "tone.set"
	var err error
	if len(filters) == 0 {
		op = "tone.clear"
		err = c.api.ClearTone(ctx)
	} else {
		err = c.api.SetTone(ctx, filters)
	}
	switch {
	case err == nil:
		// The speaker now has the current bands, so an older pending retry has nothing to do.
		c.cancelRetry()
		return nil
	case addonapi.CodeOf(err) == addonapi.CodeRateLimited:
		// Too many changes in a short time: try once more with the bands as they are then, so
		// the speaker ends on the same values Home Assistant shows.
		log.Printf("%s refused by the rate limit, retrying in %v: %v", op, toneRetryDelay, err)
		c.scheduleRetry()
		return nil
	case op == "tone.set" && addonapi.CodeOf(err) == addonapi.CodeBusy:
		// Another add-on may already hold sound.tone; log and stay alive so a later adjustment can
		// try again once the other add-on releases it.
		log.Printf("sound.tone is held by another add-on: %v", err)
		return nil
	}
	return fmt.Errorf("%s: %w", op, err)
}

func (c *controller) patchBlock(ctx context.Context, id string, blk addonapi.Block) {
	if !c.hasScreen {
		return
	}
	if err := c.api.PatchScene(ctx, addonapi.OnPage, id, blk); err != nil {
		if addonapi.CodeOf(err) == addonapi.CodeUnavailable {
			c.hasScreen = false
			log.Printf("screen unavailable; disabling page updates")
			return
		}
		log.Printf("scene.patch %s: %v", id, err)
	}
}

// setBand updates one band from either Home Assistant (fromEntity=true) or the on-device stepper
// (fromEntity=false), syncing tone, entity state, page blocks, and the debounced state save.
func (c *controller) setBand(ctx context.Context, id string, raw float64, fromEntity bool) {
	idx := bandIndex(id)
	if idx < 0 {
		return
	}
	val := clampDB(raw)
	next, _ := c.bands.Set(id, val)
	changed := next != c.bands
	c.bands = next

	if changed {
		if err := c.applyTone(ctx); err != nil {
			log.Printf("%v", err)
		}
		c.saver.Mark(c.bands)
	}
	// Always confirm back to Home Assistant on entity.command so an out-of-range or fractional
	// request settles to the clamped integer value.
	if changed || fromEntity {
		if err := c.api.SetEntity(ctx, id, float64(val)); err != nil {
			log.Printf("entity.set %s: %v", id, err)
		}
	}
	// Patch the page whenever a band changes, or when a screen stepper sent an unrounded/clamped
	// number that needs to snap back to our integer value.
	if c.hasScreen && (changed || (!fromEntity && float64(val) != raw)) {
		c.patchBlock(ctx, id, stepperBlock(bandSpecs[idx], val))
		c.patchBlock(ctx, blockValues, valuesBlock(c.bands))
	}
}

// resetFlat zeroes all three bands, clears the device tone filters, and updates HA and the page.
func (c *controller) resetFlat(ctx context.Context) {
	if c.bands.IsFlat() {
		return
	}
	prev := c.bands.Values()
	c.bands = Bands{}
	if err := c.applyTone(ctx); err != nil {
		log.Printf("%v", err)
	}
	c.saver.Mark(c.bands)
	for i, spec := range bandSpecs {
		if prev[i] == 0 {
			continue
		}
		if err := c.api.SetEntity(ctx, spec.id, float64(0)); err != nil {
			log.Printf("entity.set %s: %v", spec.id, err)
		}
		c.patchBlock(ctx, spec.id, stepperBlock(spec, 0))
	}
	c.patchBlock(ctx, blockValues, valuesBlock(c.bands))
}

func (c *controller) handleEvent(ctx context.Context, ev addonapi.Event) (stop bool) {
	switch ev.Event {
	case addonapi.EventEntityCommand:
		var cmd addonapi.EntityCommand
		if err := ev.Decode(&cmd); err != nil {
			log.Printf("entity.command decode: %v", err)
			return false
		}
		if v, ok := asFloat(cmd.State); ok {
			c.setBand(ctx, cmd.ID, v, true)
		}
	case addonapi.EventShutdown:
		return true
	}
	return false
}

func (c *controller) handleScreen(ctx context.Context, ev addonapi.ScreenEvent) {
	switch ev.Event {
	case addonapi.EventChange:
		if ev.Change.On != addonapi.OnPage {
			return
		}
		if v, ok := ev.Change.Number(); ok {
			c.setBand(ctx, ev.Change.ID, v, false)
		}
	case addonapi.EventTouch:
		if ev.Touch.On == addonapi.OnPage && ev.Touch.ID == btnFlat {
			c.resetFlat(ctx)
		}
	case addonapi.EventBack:
		if err := c.api.CloseScreen(ctx); err != nil && addonapi.CodeOf(err) != addonapi.CodeUnavailable {
			log.Printf("screen.close: %v", err)
		}
	}
}

func asFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	default:
		return 0, false
	}
}

func statePath() string {
	dir := os.Getenv(envStateDir)
	if dir == "" {
		dir = "."
	}
	return filepath.Join(dir, stateFileName)
}

func main() {
	log.SetFlags(0)
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	if err := run(ctx); err != nil {
		log.Fatal(err)
	}
}

func run(ctx context.Context) error {
	sock := os.Getenv(addonapi.EnvSocket)
	if sock == "" {
		return fmt.Errorf("%s is not set: start it from the device, or from techo5-addon-fake", addonapi.EnvSocket)
	}
	sp := statePath()
	initial, err := loadState(sp)
	if err != nil {
		// Fall back to flat rather than crash-looping if the state file was damaged.
		log.Printf("state %s unreadable (%v); starting flat", sp, err)
		initial = Bands{}
	}

	dialCtx, dialCancel := context.WithTimeout(ctx, 30*time.Second)
	client, err := addonapi.Dial(dialCtx, sock)
	if err != nil {
		dialCancel()
		return err
	}
	defer client.Close()

	// Subscribe to screen events before sending the initial scene so no early event lands on Events.
	screenCh := client.WatchScreen()

	saver := newDebouncedSaver(realClock{}, saveDebounce, initial, func(b Bands) error {
		return saveState(sp, b)
	})
	defer func() {
		if err := saver.Flush(); err != nil {
			log.Printf("save state: %v", err)
		}
	}()

	ctrl := newController(client, saver, initial)
	if err := ctrl.init(dialCtx); err != nil {
		dialCancel()
		return err
	}
	dialCancel()

	log.Printf("EQ ready: %s (screen=%t)", valuesSummary(ctrl.bands), ctrl.hasScreen)

	eventsCh := client.Events()
	for {
		select {
		case ev, ok := <-eventsCh:
			if !ok {
				return nil
			}
			opCtx, cancel := context.WithTimeout(ctx, opTimeout)
			stop := ctrl.handleEvent(opCtx, ev)
			cancel()
			if stop {
				return nil
			}
		case ev, ok := <-screenCh:
			if !ok {
				screenCh = nil
				continue
			}
			opCtx, cancel := context.WithTimeout(ctx, opTimeout)
			ctrl.handleScreen(opCtx, ev)
			cancel()
		case <-saver.C():
			if err := saver.Flush(); err != nil {
				log.Printf("save state: %v", err)
			}
		case <-ctrl.retryC():
			opCtx, cancel := context.WithTimeout(ctx, opTimeout)
			ctrl.retryTone(opCtx)
			cancel()
		case <-client.Done():
			return nil
		case <-ctx.Done():
			return nil
		}
	}
}
