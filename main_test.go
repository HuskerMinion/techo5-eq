package main

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/HuskerMinion/techo5/echod/pkg/addonapi"
)

func TestClampDB(t *testing.T) {
	cases := []struct {
		in   float64
		want int
	}{
		{0, 0},
		{-6, -6},
		{6, 6},
		{-6.1, -6},
		{-100, -6},
		{6.1, 6},
		{99, 6},
		{2.4, 2},
		{2.5, 3},
		{-2.4, -2},
		{-2.5, -3},
		{0.4, 0},
		{-0.4, 0},
		{math.NaN(), 0},
		{math.Inf(1), 6},
		{math.Inf(-1), -6},
	}
	for _, tc := range cases {
		if got := clampDB(tc.in); got != tc.want {
			t.Errorf("clampDB(%v) = %d, want %d", tc.in, got, tc.want)
		}
	}

	raw := Bands{LowMid: -12, Mid: 3, HighMid: 42}
	want := Bands{LowMid: -6, Mid: 3, HighMid: 6}
	if got := raw.Clamped(); got != want {
		t.Errorf("Clamped() = %+v, want %+v", got, want)
	}
}

func TestBuildFilters(t *testing.T) {
	if fs := buildFilters(Bands{}); fs != nil {
		t.Fatalf("buildFilters(flat) = %+v, want nil", fs)
	}

	// Single-band settings emit only that band's filter with exact gain and bandQ.
	singleCases := []struct {
		name string
		in   Bands
		want []addonapi.ToneFilter
	}{
		{
			name: "low_mid only",
			in:   Bands{LowMid: 3},
			want: []addonapi.ToneFilter{{FreqHz: 500, GainDB: 3, Q: bandQ}},
		},
		{
			name: "mid only cut",
			in:   Bands{Mid: -4},
			want: []addonapi.ToneFilter{{FreqHz: 1200, GainDB: -4, Q: bandQ}},
		},
		{
			name: "high_mid max boost",
			in:   Bands{HighMid: 6},
			want: []addonapi.ToneFilter{{FreqHz: 3000, GainDB: 6, Q: bandQ}},
		},
		{
			name: "mixed three bands",
			in:   Bands{LowMid: 2, Mid: -3, HighMid: 4},
			want: []addonapi.ToneFilter{
				{FreqHz: 500, GainDB: 2, Q: bandQ},
				{FreqHz: 1200, GainDB: -3, Q: bandQ},
				{FreqHz: 3000, GainDB: 4, Q: bandQ},
			},
		},
		{
			name: "all max cuts",
			in:   Bands{LowMid: -6, Mid: -6, HighMid: -6},
			want: []addonapi.ToneFilter{
				{FreqHz: 500, GainDB: -6, Q: bandQ},
				{FreqHz: 1200, GainDB: -6, Q: bandQ},
				{FreqHz: 3000, GainDB: -6, Q: bandQ},
			},
		},
		{
			name: "all +5 dB passes without trimming at Q=1.5",
			in:   Bands{LowMid: 5, Mid: 5, HighMid: 5},
			want: []addonapi.ToneFilter{
				{FreqHz: 500, GainDB: 5, Q: bandQ},
				{FreqHz: 1200, GainDB: 5, Q: bandQ},
				{FreqHz: 3000, GainDB: 5, Q: bandQ},
			},
		},
		{
			name: "out of range input is clamped first",
			in:   Bands{LowMid: 20, Mid: -20, HighMid: 0},
			want: []addonapi.ToneFilter{
				{FreqHz: 500, GainDB: 6, Q: bandQ},
				{FreqHz: 1200, GainDB: -6, Q: bandQ},
			},
		},
	}
	for _, tc := range singleCases {
		got := buildFilters(tc.in)
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: buildFilters(%+v) = %+v, want %+v", tc.name, tc.in, got, tc.want)
		}
		if err := addonapi.ValidToneFilters(got); err != nil {
			t.Errorf("%s: ValidToneFilters rejected %+v: %v", tc.name, got, err)
		}
	}

	// All three bands at +6 dB must trim overlapping skirts so sound1 accepts the request.
	maxAll := buildFilters(Bands{LowMid: 6, Mid: 6, HighMid: 6})
	if len(maxAll) != 3 {
		t.Fatalf("buildFilters(+6/+6/+6) returned %d filters, want 3", len(maxAll))
	}
	if err := addonapi.ValidToneFilters(maxAll); err != nil {
		t.Fatalf("buildFilters(+6/+6/+6) failed ValidToneFilters: %v", err)
	}
	for _, f := range maxAll {
		if f.GainDB < 5.0 || f.GainDB > 6.0 {
			t.Errorf("buildFilters(+6/+6/+6) filter %.0f Hz gain = %g, want in [5.0, 6.0]", f.FreqHz, f.GainDB)
		}
	}

	// Exhaustively verify every possible combination in [-6, +6]^3 passes ValidToneFilters.
	for low := minGainDB; low <= maxGainDB; low++ {
		for mid := minGainDB; mid <= maxGainDB; mid++ {
			for high := minGainDB; high <= maxGainDB; high++ {
				b := Bands{LowMid: low, Mid: mid, HighMid: high}
				fs := buildFilters(b)
				if b.IsFlat() {
					if fs != nil {
						t.Fatalf("flat bands returned %+v, want nil", fs)
					}
					continue
				}
				if err := addonapi.ValidToneFilters(fs); err != nil {
					t.Fatalf("buildFilters(%+v) failed ValidToneFilters: %v (filters=%+v)", b, err, fs)
				}
			}
		}
	}
}

// fakeDevice records every deviceAPI call for controller tests.
type fakeDevice struct {
	setTones    [][]addonapi.ToneFilter
	clearTones  int
	entities    []entityCall
	scenes      []addonapi.Block
	patches     []patchCall
	closeScreen int

	setSceneErr error
	// refuseTone refuses that many coming tone.set/tone.clear calls with rate_limited.
	refuseTone int
	refused    int
}

func (f *fakeDevice) rateLimited() error {
	if f.refuseTone > 0 {
		f.refuseTone--
		f.refused++
		return addonapi.Errorf(addonapi.CodeRateLimited, "tone.set at most %d times a second", addonapi.ToneSetsPerSecond)
	}
	return nil
}

type entityCall struct {
	id    string
	state any
}

type patchCall struct {
	on    string
	id    string
	block addonapi.Block
}

func (f *fakeDevice) SetTone(_ context.Context, filters []addonapi.ToneFilter) error {
	if err := f.rateLimited(); err != nil {
		return err
	}
	if err := addonapi.ValidToneFilters(filters); err != nil {
		return err
	}
	cp := append([]addonapi.ToneFilter(nil), filters...)
	f.setTones = append(f.setTones, cp)
	return nil
}

func (f *fakeDevice) ClearTone(_ context.Context) error {
	if err := f.rateLimited(); err != nil {
		return err
	}
	f.clearTones++
	return nil
}

func (f *fakeDevice) SetEntity(_ context.Context, id string, state any) error {
	f.entities = append(f.entities, entityCall{id: id, state: state})
	return nil
}

func (f *fakeDevice) SetScene(_ context.Context, on string, root addonapi.Block) error {
	if f.setSceneErr != nil {
		return f.setSceneErr
	}
	if err := addonapi.ValidScene(on, root, nil); err != nil {
		return err
	}
	f.scenes = append(f.scenes, root)
	return nil
}

func (f *fakeDevice) PatchScene(_ context.Context, on, id string, with addonapi.Block) error {
	f.patches = append(f.patches, patchCall{on: on, id: id, block: with})
	return nil
}

func (f *fakeDevice) CloseScreen(_ context.Context) error {
	f.closeScreen++
	return nil
}

func TestAllZeroClearsAndControllerSync(t *testing.T) {
	ctx := context.Background()
	dev := &fakeDevice{}
	clk := newFakeClock()
	saver := newDebouncedSaver(clk, saveDebounce, Bands{}, func(Bands) error { return nil })
	ctrl := newController(dev, saver, Bands{})

	// Starting flat must call tone.clear rather than tone.set, publish all three entities, and set
	// the initial page scene.
	if err := ctrl.init(ctx); err != nil {
		t.Fatalf("init failed: %v", err)
	}
	if dev.clearTones != 1 || len(dev.setTones) != 0 {
		t.Fatalf("init flat: clearTones=%d setTones=%d, want 1 and 0", dev.clearTones, len(dev.setTones))
	}
	if len(dev.entities) != 3 {
		t.Fatalf("init published %d entities, want 3", len(dev.entities))
	}
	if !ctrl.hasScreen || len(dev.scenes) != 1 {
		t.Fatalf("init scene: hasScreen=%v scenes=%d, want true and 1", ctrl.hasScreen, len(dev.scenes))
	}

	// Home Assistant sets low_mid to +3 dB.
	dev.entities = nil
	dev.patches = nil
	raw, _ := json.Marshal(addonapi.EntityCommand{ID: "low_mid", State: 3.0})
	if stop := ctrl.handleEvent(ctx, addonapi.Event{Event: addonapi.EventEntityCommand, Data: raw}); stop {
		t.Fatal("entity.command unexpectedly requested stop")
	}
	wantFilters := []addonapi.ToneFilter{{FreqHz: 500, GainDB: 3, Q: bandQ}}
	if len(dev.setTones) != 1 || !reflect.DeepEqual(dev.setTones[0], wantFilters) {
		t.Fatalf("setTones = %+v, want [%+v]", dev.setTones, wantFilters)
	}
	if len(dev.entities) != 1 || dev.entities[0] != (entityCall{id: "low_mid", state: 3.0}) {
		t.Fatalf("entities = %+v, want [{low_mid 3}]", dev.entities)
	}
	if len(dev.patches) != 2 || dev.patches[0].id != "low_mid" || dev.patches[1].id != blockValues {
		t.Fatalf("patches = %+v, want low_mid and values", dev.patches)
	}

	// Home Assistant returns low_mid to 0 dB -> all zero calls tone.clear.
	dev.patches = nil
	rawZero, _ := json.Marshal(addonapi.EntityCommand{ID: "low_mid", State: 0.0})
	ctrl.handleEvent(ctx, addonapi.Event{Event: addonapi.EventEntityCommand, Data: rawZero})
	if dev.clearTones != 2 || len(dev.setTones) != 1 {
		t.Fatalf("returning to 0: clearTones=%d setTones=%d, want 2 and 1", dev.clearTones, len(dev.setTones))
	}

	// Out-of-range Home Assistant command clamps to +6 and reports +6 back.
	dev.entities = nil
	rawHigh, _ := json.Marshal(addonapi.EntityCommand{ID: "high_mid", State: 11.0})
	ctrl.handleEvent(ctx, addonapi.Event{Event: addonapi.EventEntityCommand, Data: rawHigh})
	if ctrl.bands.HighMid != 6 {
		t.Fatalf("HighMid = %d, want 6", ctrl.bands.HighMid)
	}
	if len(dev.entities) != 1 || dev.entities[0] != (entityCall{id: "high_mid", state: 6.0}) {
		t.Fatalf("entities after clamp = %+v, want [{high_mid 6}]", dev.entities)
	}

	// On-device stepper adjusts mid to -2 dB.
	dev.entities = nil
	dev.patches = nil
	ctrl.handleScreen(ctx, addonapi.ScreenEvent{
		Event:  addonapi.EventChange,
		Change: addonapi.ChangeEvent{ID: "mid", On: addonapi.OnPage, Value: -2.0},
	})
	if ctrl.bands != (Bands{Mid: -2, HighMid: 6}) {
		t.Fatalf("bands after stepper = %+v, want {0 -2 6}", ctrl.bands)
	}
	if len(dev.entities) != 1 || dev.entities[0] != (entityCall{id: "mid", state: -2.0}) {
		t.Fatalf("entities after stepper = %+v, want [{mid -2}]", dev.entities)
	}
	if len(dev.patches) != 2 || dev.patches[0].id != "mid" || dev.patches[1].id != blockValues {
		t.Fatalf("patches after stepper = %+v, want mid and values", dev.patches)
	}

	// Tapping Flat clears tone, resets only non-zero entities, and patches the page.
	dev.entities = nil
	dev.patches = nil
	ctrl.handleScreen(ctx, addonapi.ScreenEvent{
		Event: addonapi.EventTouch,
		Touch: addonapi.TouchEvent{ID: btnFlat, On: addonapi.OnPage},
	})
	if !ctrl.bands.IsFlat() {
		t.Fatalf("bands after Flat = %+v, want flat", ctrl.bands)
	}
	if dev.clearTones != 3 {
		t.Fatalf("clearTones after Flat = %d, want 3", dev.clearTones)
	}
	if len(dev.entities) != 2 {
		t.Fatalf("entities reset by Flat = %+v, want 2 (mid and high_mid)", dev.entities)
	}
	if len(dev.patches) != 3 {
		t.Fatalf("patches after Flat = %d, want 3 (mid, high_mid, values)", len(dev.patches))
	}

	// Tapping Flat again when already flat does nothing.
	dev.entities = nil
	dev.patches = nil
	ctrl.handleScreen(ctx, addonapi.ScreenEvent{
		Event: addonapi.EventTouch,
		Touch: addonapi.TouchEvent{ID: btnFlat, On: addonapi.OnPage},
	})
	if dev.clearTones != 3 || len(dev.entities) != 0 || len(dev.patches) != 0 {
		t.Fatalf("second Flat was not a no-op: clears=%d entities=%d patches=%d",
			dev.clearTones, len(dev.entities), len(dev.patches))
	}
}

func TestHeadlessFallback(t *testing.T) {
	ctx := context.Background()
	dev := &fakeDevice{
		setSceneErr: addonapi.Errorf(addonapi.CodeUnavailable, "no screen on this device"),
	}
	clk := newFakeClock()
	saver := newDebouncedSaver(clk, saveDebounce, Bands{}, func(Bands) error { return nil })
	ctrl := newController(dev, saver, Bands{})

	if err := ctrl.init(ctx); err != nil {
		t.Fatalf("init on headless device failed: %v", err)
	}
	if ctrl.hasScreen {
		t.Fatal("hasScreen = true on headless device, want false")
	}

	raw, _ := json.Marshal(addonapi.EntityCommand{ID: "mid", State: 2.0})
	ctrl.handleEvent(ctx, addonapi.Event{Event: addonapi.EventEntityCommand, Data: raw})
	if len(dev.setTones) != 1 {
		t.Fatalf("headless entity.command did not call tone.set")
	}
	if len(dev.patches) != 0 {
		t.Fatalf("headless device sent %d scene.patch calls, want 0", len(dev.patches))
	}
}

func TestPageSceneAndPatchesValid(t *testing.T) {
	states := []Bands{
		{},
		{LowMid: 6, Mid: -6, HighMid: 3},
		{LowMid: -1, Mid: 0, HighMid: 1},
	}
	for _, b := range states {
		page := buildPage(b)
		if err := addonapi.ValidScene(addonapi.OnPage, page, nil); err != nil {
			t.Fatalf("buildPage(%+v) invalid: %v", b, err)
		}
		patched, ok, err := page.Patched(blockValues, valuesBlock(Bands{LowMid: 2, Mid: -1, HighMid: 4}))
		if err != nil || !ok {
			t.Fatalf("patch values failed: ok=%v err=%v", ok, err)
		}
		if err := addonapi.ValidScene(addonapi.OnPage, patched, nil); err != nil {
			t.Fatalf("patched values scene invalid: %v", err)
		}
		for _, spec := range bandSpecs {
			p, ok, err := page.Patched(spec.id, stepperBlock(spec, 2))
			if err != nil || !ok {
				t.Fatalf("patch %s failed: ok=%v err=%v", spec.id, ok, err)
			}
			if err := addonapi.ValidScene(addonapi.OnPage, p, nil); err != nil {
				t.Fatalf("patched %s scene invalid: %v", spec.id, err)
			}
		}
	}
}

func TestStateRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, stateFileName)

	// Missing file loads as flat without creating anything on disk.
	got, err := loadState(path)
	if err != nil {
		t.Fatalf("loadState(missing) error: %v", err)
	}
	if !got.IsFlat() {
		t.Fatalf("loadState(missing) = %+v, want flat", got)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("loadState(missing) unexpectedly created %s", path)
	}

	// Save and load back.
	want := Bands{LowMid: 2, Mid: -4, HighMid: 6}
	if err := saveState(path, want); err != nil {
		t.Fatalf("saveState failed: %v", err)
	}
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Fatalf("temp file %s.tmp was left behind", path)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat state file: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Errorf("state file mode = %o, want 600", perm)
	}
	got, err = loadState(path)
	if err != nil {
		t.Fatalf("loadState failed: %v", err)
	}
	if got != want {
		t.Fatalf("round-trip got %+v, want %+v", got, want)
	}

	// Overwrite with new values and verify clamping on hand-edited files.
	if err := os.WriteFile(path, []byte(`{"low_mid":99,"mid":-50,"high_mid":4}`), 0o600); err != nil {
		t.Fatalf("write raw json: %v", err)
	}
	got, err = loadState(path)
	if err != nil {
		t.Fatalf("loadState(out-of-range) error: %v", err)
	}
	if got != (Bands{LowMid: 6, Mid: -6, HighMid: 4}) {
		t.Fatalf("loadState(out-of-range) = %+v, want {6 -6 4}", got)
	}

	// Corrupt JSON returns an error.
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatalf("write corrupt json: %v", err)
	}
	if _, err := loadState(path); err == nil {
		t.Fatal("loadState(corrupt) returned nil error, want error")
	}
}

// fakeClock drives debouncedSaver deterministically with no sleeps.
type fakeClock struct {
	now    time.Time
	timers []*fakeTimer
}

func newFakeClock() *fakeClock {
	return &fakeClock{now: time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)}
}

func (c *fakeClock) Now() time.Time { return c.now }

func (c *fakeClock) NewTimer(d time.Duration) timer {
	t := &fakeTimer{
		clk:      c,
		deadline: c.now.Add(d),
		active:   true,
		ch:       make(chan time.Time, 1),
	}
	c.timers = append(c.timers, t)
	if d <= 0 {
		t.fire(c.now)
	}
	return t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.now = c.now.Add(d)
	for _, t := range c.timers {
		if t.active && !t.deadline.After(c.now) {
			t.fire(c.now)
		}
	}
}

type fakeTimer struct {
	clk      *fakeClock
	deadline time.Time
	active   bool
	ch       chan time.Time
}

func (t *fakeTimer) C() <-chan time.Time { return t.ch }

func (t *fakeTimer) fire(at time.Time) {
	t.active = false
	select {
	case t.ch <- at:
	default:
	}
}

func (t *fakeTimer) Stop() bool {
	was := t.active
	t.active = false
	select {
	case <-t.ch:
	default:
	}
	return was
}

func (t *fakeTimer) Reset(d time.Duration) bool {
	was := t.Stop()
	t.deadline = t.clk.now.Add(d)
	t.active = true
	if d <= 0 {
		t.fire(t.clk.now)
	}
	return was
}

func TestDebouncedSaver(t *testing.T) {
	clk := newFakeClock()
	var writes []Bands
	saver := newDebouncedSaver(clk, saveDebounce, Bands{}, func(b Bands) error {
		writes = append(writes, b)
		return nil
	})

	// No changes means no active timer and no write on Flush.
	if saver.C() != nil {
		t.Fatal("initial saver.C() != nil, want nil")
	}
	if err := saver.Flush(); err != nil {
		t.Fatalf("initial Flush error: %v", err)
	}
	if len(writes) != 0 {
		t.Fatalf("initial writes = %d, want 0", len(writes))
	}

	// First change arms the 2 s timer; advancing 1.9 s must not fire it.
	saver.Mark(Bands{LowMid: 1})
	clk.Advance(1900 * time.Millisecond)
	select {
	case <-saver.C():
		t.Fatal("debounce fired too early at 1.9 s")
	default:
	}

	// Second change at 1.9 s resets the 2 s window to 3.9 s.
	saver.Mark(Bands{LowMid: 2, HighMid: -1})
	clk.Advance(1500 * time.Millisecond) // now 3.4 s
	select {
	case <-saver.C():
		t.Fatal("debounce fired before reset deadline (3.4 s < 3.9 s)")
	default:
	}
	if len(writes) != 0 {
		t.Fatalf("writes before deadline = %d, want 0", len(writes))
	}

	// Advancing to 3.9 s fires the timer once and persists only the final value.
	clk.Advance(500 * time.Millisecond) // now 3.9 s
	select {
	case <-saver.C():
		if err := saver.Flush(); err != nil {
			t.Fatalf("Flush after debounce: %v", err)
		}
	default:
		t.Fatal("debounce did not fire at 3.9 s")
	}
	wantFirst := Bands{LowMid: 2, HighMid: -1}
	if len(writes) != 1 || writes[0] != wantFirst {
		t.Fatalf("writes after debounce = %+v, want [%+v]", writes, wantFirst)
	}

	// Moving away and back to the already-saved values within 2 s cancels the write completely.
	saver.Mark(Bands{LowMid: 3, HighMid: -1})
	clk.Advance(1 * time.Second)
	saver.Mark(wantFirst)
	if saver.C() != nil {
		t.Fatal("reverting to saved state left timer active")
	}
	clk.Advance(10 * time.Second)
	if len(writes) != 1 {
		t.Fatalf("reverted change caused a write: %+v", writes)
	}

	// Shutdown flush persists a pending change immediately and prevents a later duplicate write.
	wantSecond := Bands{LowMid: 2, Mid: -2, HighMid: -1}
	saver.Mark(wantSecond)
	clk.Advance(500 * time.Millisecond)
	if err := saver.Flush(); err != nil {
		t.Fatalf("shutdown Flush: %v", err)
	}
	if len(writes) != 2 || writes[1] != wantSecond {
		t.Fatalf("writes after shutdown Flush = %+v, want second=%+v", writes, wantSecond)
	}
	clk.Advance(10 * time.Second)
	if saver.C() != nil {
		t.Fatal("Flush left debounce timer active")
	}
	if len(writes) != 2 {
		t.Fatalf("duplicate write after Flush: %+v", writes)
	}
}

// TestRateLimitedToneRetries checks that tone calls the daemon refuses for its rate limit end with
// the current bands applied: one coalesced retry, canceled by a later successful apply.
func TestRateLimitedToneRetries(t *testing.T) {
	ctx := context.Background()
	dev := &fakeDevice{}
	clk := newFakeClock()
	saver := newDebouncedSaver(clk, saveDebounce, Bands{}, func(Bands) error { return nil })
	ctrl := newController(dev, saver, Bands{})
	if err := ctrl.init(ctx); err != nil {
		t.Fatalf("init failed: %v", err)
	}

	// A burst: the daemon refuses the next three changes.
	dev.refuseTone = 3
	ctrl.setBand(ctx, "low_mid", 4, true)
	ctrl.setBand(ctx, "low_mid", -2, true)
	ctrl.setBand(ctx, "mid", 3, true)
	if dev.refused != 3 || len(dev.setTones) != 0 {
		t.Fatalf("refused=%d setTones=%d, want 3 and 0", dev.refused, len(dev.setTones))
	}
	if n := len(clk.timers); n != 2 { // the saver's and one retry
		t.Fatalf("%d timers armed, want 2 (save + one coalesced retry)", n)
	}
	select {
	case <-ctrl.retryC():
		t.Fatal("retry fired before its delay")
	default:
	}
	clk.Advance(toneRetryDelay)
	select {
	case <-ctrl.retryC():
		ctrl.retryTone(ctx)
	default:
		t.Fatal("retry did not fire after its delay")
	}
	want := buildFilters(Bands{LowMid: -2, Mid: 3})
	if len(dev.setTones) != 1 || !reflect.DeepEqual(dev.setTones[0], want) {
		t.Fatalf("after retry setTones=%+v, want one call with %+v", dev.setTones, want)
	}
	if ctrl.retryC() != nil {
		t.Fatal("a retry is still pending after a successful apply")
	}

	// A refused retry arms one more; a successful change before it fires cancels it.
	dev.refuseTone = 1
	ctrl.setBand(ctx, "high_mid", 2, true)
	if ctrl.retryC() == nil {
		t.Fatal("no retry armed after a refusal")
	}
	ctrl.setBand(ctx, "high_mid", 1, true)
	if ctrl.retryC() != nil {
		t.Fatal("successful apply did not cancel the pending retry")
	}
	want = buildFilters(Bands{LowMid: -2, Mid: 3, HighMid: 1})
	if last := dev.setTones[len(dev.setTones)-1]; !reflect.DeepEqual(last, want) {
		t.Fatalf("last setTone=%+v, want %+v", last, want)
	}

	// tone.clear refused (back to flat) is retried as a clear.
	dev.refuseTone = 1
	ctrl.resetFlat(ctx)
	clears := dev.clearTones
	clk.Advance(toneRetryDelay)
	select {
	case <-ctrl.retryC():
		ctrl.retryTone(ctx)
	default:
		t.Fatal("tone.clear retry did not fire")
	}
	if dev.clearTones != clears+1 {
		t.Fatalf("clearTones=%d, want %d after the retry", dev.clearTones, clears+1)
	}
}
