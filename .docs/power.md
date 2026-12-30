# Power / Battery

Battery-critical behavior is handled by **UPower** (not logind), lid and
power-key actions are handled by **logind**, and **TLP** owns the power profile.

## Hibernation

Hibernation works (swap 16.4G > RAM, `resume=UUID=…` in cmdline matching
`/sys/power/resume`, `resume` mkinitcpio hook, `CanHibernate=yes`), but it
failed whenever the **rclone FUSE mount** `/mnt/mac-stash` was active: the
kernel aborted freezing with `1 tasks refusing to freeze` (`kded6` in
`fuse_lookup`) → `Failed to put system to sleep … Device or resource busy`.
That affects all three triggers (critical battery via UPower, hibernate button,
lid close on battery): they request hibernate correctly, then it rolls back.

**Fix — system unit `/etc/systemd/system/mac-stash-sleep.service`** (stops the
rclone user unit before sleep and restarts it on wake):

```ini
[Unit]
Description=Unmount mac-stash rclone FUSE mount before sleep
Before=sleep.target
StopWhenUnneeded=yes

[Service]
Type=oneshot
RemainAfterExit=yes
ExecStart=/usr/bin/systemctl --user -M manu343726@.host stop mac-stash.service
ExecStop=/usr/bin/systemctl --user -M manu343726@.host start mac-stash.service

[Install]
WantedBy=sleep.target
```

Enable with `systemctl enable mac-stash-sleep.service`; test with
`systemctl start mac-stash-sleep.service` (unmounts) and
`systemctl stop mac-stash-sleep.service` (remounts).

**Who handles the lid/button nowadays:** in the Plasma/Wayland session
**PowerDevil** holds a `block` inhibitor on `handle-lid-switch` and
`handle-hibernate-key` (`systemd-inhibit --list`) and calls logind's
`Hibernate` itself; `xfce4-power-manager` is not running. `~/.config/powerdevilrc`
has `[Battery] LidAction=2` (hibernate) and `[AC] LidAction=0` (ignore), matching
the logind policy. Also note `/etc/systemd/logind.conf.d/99-lid-external-power.conf`
must keep its `[Login]` section header or logind ignores the drop-in.

**Probe:**
```sh
grep -iE 'Freezing|Failed to put system to sleep' <(journalctl -b -3 --no-pager)
findmnt -t fuse.rclone /mnt/mac-stash
```

## Critical battery → hibernate

When the battery hits the critical-action threshold, the machine hibernates
instead of suspending.

**File:** `/etc/UPower/UPower.conf`
```
UsePercentageForPolicy=true
PercentageLow=20.0
PercentageCritical=5.0
PercentageAction=2.0
CriticalPowerAction=Hibernate
```

- The action fires when the battery drops to `PercentageAction` (2%), or
  `TimeAction` remaining if that comes first.
- UPower 1.91 calls `HibernateWithFlags(SD_LOGIND_SKIP_INHIBITORS)`, so no app
  inhibitor can block the hibernate.
- `CanHibernate` must report `yes` (logind), which requires a swap device at
  least the size of RAM plus the `resume` mkinitcpio hook. On this machine:
  swap partition `/dev/nvme0n1p3` (16.4G) > 14G RAM, `resume` hook present.

**Verify:**
```sh
busctl call org.freedesktop.login1 /org/freedesktop/login1 org.freedesktop.login1.Manager CanHibernate
# → s "yes"
systemd-inhibit --list   # upowerd should only hold the "Pause device polling" delay lock
```

To (re)apply after a fresh install:
```bash
sudo sed -i 's/^CriticalPowerAction=Auto$/CriticalPowerAction=Hibernate/' /etc/UPower/UPower.conf
sudo systemctl restart upower
```

## Lid close → ignore on AC, hibernate on battery

**File:** `/etc/systemd/logind.conf`
```
HandleLidSwitch=hibernate
HandleLidSwitchExternalPower=ignore
```

- **Plugged in / charging (AC): the lid does nothing.** Closing the lid must
  never suspend while docked, because the machine is meant to keep running.
  `HandleLidSwitchExternalPower=ignore` is what enforces this — do not set it
  back to `suspend` (the systemd default on most distros is `suspend`, which is
  exactly the bug this replaces).
- **On battery: the lid hibernates.** `HandleLidSwitch=hibernate` keeps the
  running state across a long unplugged period instead of draining the battery.

`HandleLidSwitchDocked=` is left at its default, which is already `ignore`, so a
lid close while docked (docking station, or more than one display connected)
is inert too. logind's precedence is: docked/external-display first, then
external power, then the plain `HandleLidSwitch` battery case.

**Note:** in the Plasma/Wayland session **KDE PowerDevil** (`org_kde_powerdevil`)
takes a `block` inhibitor on `handle-lid-switch` / `handle-hibernate-key` and
then asks logind to hibernate; logind's `HandleLidSwitch=` values are still the
right fallback (and what applies outside Plasma). `xfce4-power-manager` is not
installed/running in that session — its XML is stale config and not the actor.

To (re)apply after a fresh install:
```bash
sudo sed -i 's/^HandleLidSwitchExternalPower=.*/HandleLidSwitchExternalPower=ignore/' /etc/systemd/logind.conf
sudo systemctl kill -s HUP systemd-logind   # reload; do NOT restart (avoids dropping sessions)
```

**Verify:**
```sh
systemd-analyze cat-config systemd/logind.conf | grep HandleLidSwitch
# → HandleLidSwitch=hibernate
# → HandleLidSwitchExternalPower=ignore
```

## GPU modes (supergfxctl)

GPU switching is handled by **supergfxctl** (supergfxd). File:
`/etc/supergfxd.conf` (system file, not in this repo).

```
{
  "mode": "Integrated",      // current/persisted mode
  "always_reboot": true,     // IMPORTANT, see below
  "logout_timeout_s": 180,
  "hotplug_type": "None"
}
```

- This machine normally runs **Integrated** (dGPU off, best battery). Switch to
  **Hybrid** only when the dGPU is needed (e.g. Beyond All Reason).
- **`always_reboot: true` is required.** Without it, supergfxd waits for a
  logout before completing a mode switch, but its `wait_logout` **hardcodes a
  30s timeout** (`src/actions.rs`, still present upstream as of 5.2.7/master)
  and *ignores* `logout_timeout_s`. If no logout happens in 30s the switch
  errors and **reverts**, and `/etc/supergfxd.conf` is never updated to the new
  mode — so after a reboot you're back in Integrated. With `always_reboot: true`
  the switch runs immediately, persists `"mode"` to the config, and a later
  reboot keeps the chosen mode.
- The `resources`/`tmuxbar` plugins read the mode via `supergfxctl -g` and show
  it in the tmux bar (`gpu-profile-widget`: IGPU/HYBRID/NVIDIA/EGPU).

Switch (dmenu bound script `~/.local/bin/gpu-profile`, or
`dotfilesctl gpu set-profile --mode=HYBRID`), then reboot to complete:

```bash
supergfxctl -m Hybrid        # → "A reboot is required..."
systemctl restart supergfxd  # after editing /etc/supergfxd.conf
supergfxctl -g               # verify current mode
```

## Perfiles TLP por fuente (default: ahorro)

`/etc/tlp.d/profiles.conf` declara el perfil por fuente. Desde **2026-11-28**
ambas fuentes usan `power-saver`:

```
TLP_PROFILE_AC=SAV     # plugged in  -> power-saver (default; raise by hand for heavy work)
TLP_PROFILE_BAT=SAV    # on battery  -> power-saver
```

El portátil es un cliente fino (juego por streaming desde PCGORDO, compilación
en el homelab), así que el consumo en reposo importa más que la CPU local. El
conjunto `PRF` (performance: `boost=1`, tope 4785000, governor `performance`,
`PLATFORM_PROFILE_ON_AC=performance`) sigue configurado para subirlo a mano:

```bash
tlpctl set performance     # sin root (tlp-pd por D-Bus); vuelve a SAV en el próximo ciclo de corriente
```

En KDE: `Meta+Ctrl+P` (o KRunner → `power-profile`). En i3: `$mod+Ctrl+p`.
Verificación: `tlpctl get` y `cat /sys/firmware/acpi/platform_profile`
(`quiet` en SAV, `performance` en PRF).

## Relacionado

- TLP power profiles and CPU tuning live in `/etc/tlp.d/profiles.conf` — see
  `AGENTS.md` rule 11.
- The NVIDIA udev override (`/etc/udev/rules.d/60-nvidia.rules`) is documented
  in `AGENTS.md` rule 10.