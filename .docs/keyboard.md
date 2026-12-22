# Keyboard layout

## Layouts

| Layout | Description |
|--------|-------------|
| `us` | US QWERTY (default) |
| `es` | Spanish QWERTY |

Toggle between layouts with **Alt+Shift**.

## System config

Set via `localectl` and persisted in `/etc/X11/xorg.conf.d/00-keyboard.conf`:

```
XkbLayout:  us,es
XkbOptions: grp:alt_shift_toggle
```

## Indicators

- **sbxkb** — tray icon showing current layout (`us` / `es`)
- **Tmux layout_info** — shows current layout in status bar via `xkb-switch`

## i3 integration

The i3 config runs `exec_always setxkbmap -layout us,es -option grp:alt_shift_toggle` so the layout survives i3 reloads.

## Backlight

The keyboard backlight is controlled by the dotfilesd `kbdbacklight` plugin
(`~/.config/dotfilesd/plugins/kbdbacklight`). It has two paths:

- **sysfs (preferred).** On the current kernel (`6.12.117-1-MANJARO`) hid-asus
  probes the keyboard correctly and exposes
  `/sys/class/leds/asus::kbd_backlight` (`brightness`, `max_brightness` = 3,
  `device` symlink to the N-KEY HID collection `0003:0B05:19B6.0004`). The
  plugin writes the brightness level there.
- **HID feature reports (fallback).** On earlier 6.12.y kernels hid-asus failed
  the probe and the LED class device did not exist. In that case the plugin
  discovers the N-KEY keyboard collection dynamically under
  `/sys/bus/hid/devices/0003:0B05:19B6.*` (bound to the `asus` driver; chosen
  via the LED's `device` symlink when present, otherwise the `input0`
  keyboard collection, otherwise the first in sorted order — HID minor numbers
  change across boots), opens its `/dev/hidrawN` node, and replays the driver's
  init sequence before every level change.

Quick health check:

```sh
dotfilesctl kbdbacklight get-state
```

On the current kernel this should report
`driver: BACKLIGHT_DRIVER_SYSFS (/sys/class/leds/asus::kbd_backlight)`.
`BACKLIGHT_DRIVER_HID` means the LED was absent or unwritable and the hidraw
fallback is in use; `BACKLIGHT_DRIVER_UNAVAILABLE` reports the real error in
`driver_detail` (typically a missing udev rule / permission).

### Driver history and why the HID fallback replays init

When the plugin was first written, `asus::kbd_backlight` did not exist on this
machine: `hid-asus` failed to register it at every boot:

```
asus 0003:0B05:19B6.0002: Fixing up Asus N-Key report descriptor
asus 0003:0B05:19B6.0002: using HID for asus::kbd_backlight
asus 0003:0B05:19B6.0002: Asus failed to request functions: -75
asus 0003:0B05:19B6.0002: Failed to initialize backlight.
```

and `asusd` reported the same thing from userspace:

```
[ERROR asusd::aura_types] Keyboard backlight error: MissingFunction("KeyboardLed:new(), asus::kbd_backlight not found")
```

Two independent things collided on those kernels.

**1. The probe fails.** `asus_use_hid_led_dmi_ids` in
`drivers/platform/x86/asus-wmi-leds-ids.h` matches `DMI_PRODUCT_FAMILY = "ROG Flow"`, so
`asus_kbd_wmi_led_control_present()` deliberately returns false and forces HID control even
though the WMI path exists. Then a 6.12.y refactor made `asus_kbd_register_leds()` call
`asus_kbd_get_functions()` for **every** keyboard, including ROG N-KEY ones — the 6.12.0 code
had a `QUIRK_ROG_NKEY_KEYBOARD` branch that skipped it. That probe issues a `GET_REPORT` on
feature report `0x5a` asking for `FEATURE_KBD_REPORT_SIZE` (16) bytes and gets `-EOVERFLOW`,
so the driver bails out with "Failed to initialize backlight" before
`devm_led_classdev_register()`.

**2. The early return also skips the LED endpoint init — this is the part that matters.**
The two problems are not independent. Comparing the two versions of `asus_kbd_register_leds()`:

```c
/* 6.12.0 — N-KEY branch, get_functions never called */
if (quirks & QUIRK_ROG_NKEY_KEYBOARD) {
        asus_kbd_init(hdev, FEATURE_KBD_REPORT_ID);        /* 0x5a */
        asus_kbd_init(hdev, FEATURE_KBD_LED_REPORT_ID1);   /* 0x5d */
        asus_kbd_init(hdev, FEATURE_KBD_LED_REPORT_ID2);   /* 0x5e */
} else {
        asus_kbd_init(hdev, FEATURE_KBD_REPORT_ID);
        asus_kbd_get_functions(hdev, &kbd_func, FEATURE_KBD_REPORT_ID);
        ...
}

/* 6.12.y — get_functions moved first, and it returns early on error */
ret = asus_kbd_init(hdev, FEATURE_KBD_REPORT_ID);        /* 0x5a */
ret = asus_kbd_get_functions(hdev, &kbd_func, FEATURE_KBD_REPORT_ID);
if (ret < 0)
        return ret;                                       /* <-- we bail out here */
...
if (quirks & QUIRK_ROG_NKEY_KEYBOARD) {
        asus_kbd_init(hdev, FEATURE_KBD_LED_REPORT_ID1);   /* 0x5d — NEVER RUNS */
        asus_kbd_init(hdev, FEATURE_KBD_LED_REPORT_ID2);   /* 0x5e — NEVER RUNS */
}
```

hid-asus labels `0x5d` and `0x5e` *"The LED endpoint is initialised in two HID"*, and a
brightness report is **silently ignored while they stay dormant**. So the `-EOVERFLOW` does
not merely cost us a sysfs file — it leaves the keyboard's LED endpoints uninitialised for
the whole session. That is why writing `5a ba c5 c4 <level>` on its own does nothing, and it
is what the HID fallback has to work around by replaying the three handshakes (`0x5a`,
`0x5d`, `0x5e` with payload `"ASUS Tech.Inc.\0"`) before the brightness report.

This was fixed upstream by Antheas Kapenekakis' series *"HID: asus: Fix ASUS ROG Laptop's
Keyboard backlight handling"* (v11, Jan 2026), which moves backlight handling under
`asus-wmi`/`asus_hid` and deletes `asus-wmi-leds-ids.h`. It is in `master` (7.x); the
current 6.12.117 Manjaro kernel now probes successfully and exposes the LED class device,
so the plugin takes the sysfs path. The HID fallback and init replay remain for kernels
where the LED is absent.

### The keys themselves are fine

The N-KEY HID device advertises `KEY_KBDILLUMTOGGLE`, `KEY_KBDILLUMUP` and
`KEY_KBDILLUMDOWN`, and X maps them to:

| evdev code | X keycode | keysym |
|------------|-----------|--------|
| 228 | 236 | `XF86KbdLightOnOff` |
| 229 | 237 | `XF86KbdBrightnessDown` |
| 230 | 238 | `XF86KbdBrightnessUp` |

These are **Fn+F2** (down) and **Fn+F3** (up) on this model, not the usual F5/F6;
toggle emits `XF86KbdLightOnOff`. The events arrive in X and no extra
`xbindkeys`/`libinput` layer is needed.

### Plugin commands, state and configuration

The `kbdbacklight` plugin replaced the old `~/.local/bin/kbd-backlight` script
(now deleted). It is bound in `~/.i3/config`:

```
bindsym XF86KbdBrightnessUp   exec --no-startup-id dotfilesctl kbdbacklight step-level --delta=1
bindsym XF86KbdBrightnessDown exec --no-startup-id dotfilesctl kbdbacklight step-level --delta=-1
bindsym XF86KbdLightOnOff     exec --no-startup-id dotfilesctl kbdbacklight toggle
```

Commands:

| Command | Purpose |
|---------|---------|
| `dotfilesctl kbdbacklight get-state` | Level, max level, active driver + detail, restore level, auto-dim state and timeout. |
| `dotfilesctl kbdbacklight set-level --level N` | Absolute level (0–3); clamped. `--keep-restore` preserves the dim-restore level. |
| `dotfilesctl kbdbacklight step-level --delta N` | Relative change; from 0 any positive step goes to 1. `--keep-restore` as above. |
| `dotfilesctl kbdbacklight toggle` | Switch between current level and off (restores the saved level when turning on). |
| `dotfilesctl kbdbacklight get-config` | Auto-dim settings and config path. |
| `dotfilesctl kbdbacklight set-config --config.timeout-seconds=... --config.enabled=... --config.respect-fullscreen=...` | Replace the whole auto-dim config (proto3 semantics: send every field). |

On Plasma, brightness keys are not routed through this plugin: PowerDevil
hands the change to UPower, which writes the same sysfs LED via `hid-asus`
(or `asusctl` writes it directly). On i3 the plugin does the writing. The
plugin therefore syncs its cached level from `/sys/class/leds/asus::kbd_backlight/brightness`
at the start of `step-level`, `toggle`, `get-state` and before deciding to
auto-dim: an external non-zero change while not dimmed becomes both the current
level and the restore level (persisted to `.level`). An external change to 0 is
ambiguous (user off or dimmed), so the restore level is preserved.

Auto-dim subscribes to the `idle` plugin's `Watch` stream and turns the
backlight off after the configured inactivity timeout; a fullscreen window
suppresses dimming when `respect_fullscreen` is true. The restore level is
kept separate from the current level, so dimming to 0 never overwrites the
user's chosen brightness.

- Config file: `~/.config/dotfilesd/kbdbacklight.json` (`timeout_seconds`
  default 300, minimum 60 or 0 to disable; `enabled`; `respect_fullscreen`).
- Persisted restore level: `~/.config/dotfilesd/kbdbacklight.json.level`.
- On startup the plugin initializes `level` (and `restore` if > 0) from
  `/sys/class/leds/asus::kbd_backlight/brightness` when sysfs is available —
  systemd-backlight's restored hardware value is authoritative. Without sysfs
  it keeps the defaults (`level=1`, `restore=1`).

### Required udev rule

The sysfs `brightness` attribute is `root:root 0644` and the hidraw node is
`root:root 0600`, so the seat user cannot write them unprivileged. The installed
`/etc/udev/rules.d/99-asus-kbd-backlight.rules` covers both paths:

```sh
sudo tee /etc/udev/rules.d/99-asus-kbd-backlight.rules <<'EOF'
# .docs/keyboard.md -- access to the ROG Flow X13 keyboard backlight.
# Preferred path: kernel LED class asus::kbd_backlight (hid-asus registers it
# on this kernel). Fallback: hidraw feature reports on the N-KEY collection;
# the HID minor number changes across boots, hence the wildcard.
# MODE/GROUP only affect device nodes, so the sysfs brightness attribute is
# chgrp/chmod'ed explicitly for the wheel group.
SUBSYSTEM=="leds", KERNEL=="asus::kbd_backlight", RUN+="/usr/bin/chgrp wheel /sys/class/leds/asus::kbd_backlight/brightness", RUN+="/usr/bin/chmod 0660 /sys/class/leds/asus::kbd_backlight/brightness"
SUBSYSTEM=="hidraw", KERNELS=="0003:0B05:19B6.*", MODE="0660", GROUP="wheel"
EOF

sudo udevadm control --reload && sudo udevadm trigger
```

`MODE`/`GROUP` only apply to device nodes under `/dev`, and the LED class
device has no `/dev` node — so the leds rule uses `RUN+=` to `chgrp wheel` and
`chmod 0660` the sysfs `brightness` attribute itself. The hidraw wildcard is
required because HID minor numbers are assigned dynamically at boot and change
across USB rebinds (e.g. `.0004` became `.024E` after a rebind). `GROUP="wheel"`
is deliberate: the user is already in `wheel`, so no `usermod` and no new
privilege. The trigger applies the rule to already-present nodes; on the next
boot udev applies it when the nodes appear. Re-run the trigger after editing the
rule; if the plugin is running without permission to the LED or hidraw node,
reload it with `dotfilesctl plugin unload kbdbacklight` and
`dotfilesctl plugin load kbdbacklight`.

### Debugging

```sh
# Does the kernel expose the LED, and what does it read?
ls -l /sys/class/leds/asus::kbd_backlight/
cat /sys/class/leds/asus::kbd_backlight/brightness

# Which N-KEY collections are bound to asus, and where is their hidraw node?
for d in /sys/bus/hid/devices/0003:0B05:19B6.*; do
  echo "$d: $(cat "$d/uevent" | grep HID_PHYS) $(ls "$d/hidraw" 2>/dev/null)"
done

# Plugin's view of driver, level and auto-dim:
dotfilesctl kbdbacklight get-state
```

### Troubleshooting: brightness changes but the physical backlight stays dark

Symptoms:

- Plasma's brightness OSD / Fn keys appear to work, and
  `/sys/class/leds/asus::kbd_backlight/brightness` (and `get-state`'s `level`)
  changes, but the physical keyboard backlight stays dark.
- Typically after suspend, unplugging a dock/KVM, or the laptop sitting
  lid-closed: `asusd` has left the **Aura keyboard power state** disabled, so
  the firmware keeps the LED off regardless of the kernel's brightness value.

Checks:

```sh
asusctl leds get
cat /etc/asusd/aura_19b6.ron
busctl --system get-property xyz.ljones.Asusd /xyz/ljones/aura/19b6_2_3 xyz.ljones.Aura LedPower
```

In `/etc/asusd/aura_19b6.ron`, the keyboard entry under `enabled.states` should
have `boot: true`, `awake: true`, `sleep: true`, `shutdown: true` and
`brightness: High`. If the states are all `false` (or brightness `Off`), that is
the cause — not a broken key binding, plugin or permission rule.

Fix:

```sh
asusctl aura power keyboard --boot --awake --sleep --shutdown
asusctl leds set high
```

After that the keys work again. Both control paths drive the same sysfs LED:
on Plasma, PowerDevil → UPower → kernel `hid-asus` → sysfs directly; on i3 the
`kbdbacklight` plugin writes sysfs (and now syncs its cached level from sysfs
before stepping/toggling/reading and before auto-dim, so Plasma or `asusctl`
changes are not clobbered).
