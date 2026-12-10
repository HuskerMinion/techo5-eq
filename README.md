# Mid EQ for TECHO5

A TECHO5 add-on that adds three midrange peaking EQ bands on top of the device's built-in Bass and
Treble shelves using the `sound.tone` capability (`sound1`). Adjust the bands from Home Assistant or
from the add-on's page on Echo Shows and the Echo Spot (under the **Add-ons** tab or ring menu).

Idea and band design: gitze ([#927](https://github.com/HuskerMinion/techo5/issues/927)).

## Bands

| Band | Center frequency | Range | Step | Q |
| --- | --- | --- | --- | --- |
| Low mid | 500 Hz | -6 to +6 dB | 1 dB | 1.5 |
| Mid | 1.2 kHz | -6 to +6 dB | 1 dB | 1.5 |
| High mid | 3 kHz | -6 to +6 dB | 1 dB | 1.5 |

All three bands default to `0 dB`. When all three are at `0 dB` (or when you tap **Flat** on the
page), the add-on calls `tone.clear` so the device's audio output is completely untouched and
`sound.tone` is released.

`Q = 1.5` (~0.95 octaves wide) keeps each band broad and natural across the ~1.3-octave spacing
between centers without letting neighboring skirts pile up past `sound1`'s `+6 dB` combined-boost
limit. If multiple bands are pushed to `+6 dB` together, overlapping peaks are gently trimmed in
`0.5 dB` steps so the combined response stays within the device's `+6 dB` ceiling.

## Install

Install **Mid EQ** (`techo5-eq`) from TECHO5's add-on catalog on the device's setup page.

- **Echo Shows and the Echo Spot** (`addon.json`): capabilities `entities`, `screen`, `sound.tone`;
  the catalog requires `api1`, `screen1`, `sound1`
- **Echo Dots and the Echo 2nd gen** (`addon-dot.json`, from 0.1.1): the same add-on without the
  `screen` capability, since they have no screen; capabilities `entities`, `sound.tone`; the catalog
  requires `api1`, `sound1`
- **Memory**: 16 MB, unprivileged (`root: false`), no open ports

On Echo Shows and the Echo Spot, open the **Add-ons** tab (or ring menu) to use the three band
steppers and the **Flat** button. On the Dots and the Echo 2nd gen, the bands are set from their Home
Assistant entities.

## Home Assistant entities

TECHO5 creates three `number` entities (`-6` to `+6 dB`, step `1`, unit `dB`) prefixed with the
device name and `addon_techo5_eq_`:

- `number.<device>_addon_techo5_eq_low_mid` — Low mid (500 Hz)
- `number.<device>_addon_techo5_eq_mid` — Mid (1.2 kHz)
- `number.<device>_addon_techo5_eq_high_mid` — High mid (3 kHz)

Changes made in Home Assistant and on the device screen stay in sync in both directions.

## Flash writes

The three band values are saved in the add-on's state folder as a tiny JSON file (`eq.json`, about
36–42 bytes). Nothing is written on startup, while idle, or if you adjust a band and return it to
its saved value within 2 seconds. Rapid changes are collapsed by a 2-second debounce and written
atomically once adjustments settle (or immediately on shutdown).

- **Idle**: `0 bytes/day`
- **Typical use (1–5 saved tweaks/day)**: ~`40–200 bytes/day` of JSON (~`4–20 KiB/day` on flash at
  one 4 KiB filesystem block per save), compared to TECHO5's ~35 MB/day baseline.
- **Audio filters**: kept in RAM only by the daemon (`0 bytes` written on `tone.set` / `tone.clear`).

## Try it without a device

Run it against TECHO5's fake daemon:

```
cd techo5/echod
go run ./cmd/techo5-addon-fake -manifest ../../techo5-eq/addon.json -png /tmp/eq.png -- ../../techo5-eq/techo5-eq
```

Pass `-family spot` to preview the Echo Spot layout, or `-family dot` to verify the headless
fallback.

## Build

```
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-s -w" -o techo5-eq-arm64 .
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath -ldflags "-s -w" -o techo5-eq-arm .
```

## License

MIT
