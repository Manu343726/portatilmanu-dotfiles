# Plasma junto a i3 (elección de sesión en LightDM)

Estado: **pendiente de ejecutar**. Nada instalado ni modificado todavía (2026-11-28).

## Objetivo

Instalar KDE Plasma y poder elegir en el login entre **i3** (X11, el de siempre) y
**Plasma** (Wayland en esta versión), sin romper nada del escritorio actual.

## Punto de partida (medido 2026-11-28)

| Cosa | Estado |
|---|---|
| Display manager | `lightdm` 1.33.1 + `lightdm-slick-greeter` (soporta X11 **y** Wayland) |
| Sesiones instaladas | solo `i3.desktop` / `i3-with-shmlog.desktop` (X11) |
| Autologin | **activo**: `autologin-user=manu343726`, `user-session=i3` |
| Plasma | no instalado (solo `kwindowsystem` suelto) |
| Disco | 641 GB libres en `/` |

Plasma 6.8 de los repos de Manjaro **solo publica sesión Wayland**
(`/usr/share/wayland-sessions/plasma.desktop`); no existe paquete
`plasma-x11-session`. La convivencia es por tanto limpia: i3 sigue en X11,
Plasma arranca en Wayland y LightDM elige entre ambos.

## Bloqueante: el sistema está por detrás de la db de pacman

`/var/lib/pacman/sync` está sincronizada el 2026-11-25 (pamac sincroniza cada
hora) pero el último `-Syu` completo es del **2026-11-13**: hay **564 paquetes
pendientes** (kernel 6.12.112 → 6.12.117, `nvidia-dkms` 615.71.09 → 620.70.06,
`openssl` 3 → 4.1, `mesa`, `lightdm-slick-greeter`…).

Por eso `pacman -S plasma` **no se puede** instalar directamente: resolvería
contra la db nueva y haría una actualización parcial, que pacman rechaza:

```
:: installing openssl (4.1.0-1) breaks dependency 'libcrypto.so=3-64' required by zerotier-one
:: installing openssl (4.1.0-1) breaks dependency 'libcrypto.so=3-64' required by virtualbox
```

En Manjaro las actualizaciones parciales no están soportadas (romperían Qt/KF6 y
ZeroTier, que es la vía de rescate del homelab). **Orden obligatorio: `-Syu`
completo → instalar Plasma → reiniciar.**

## Procedimiento

Todo con una sola invocación de sudo (un único prompt). Hacerlo **con el portátil
sin uso** (no en mitad de una partida: el update reinstala kernel, driver NVIDIA,
mesa y Qt; y el cambio de autologin solo se aplica al cerrar sesión).

1. **Actualización completa**

   ```bash
   pacman -Syu
   openssl-3            # solo si se quiere conservar hexchat (AUR, enlaza libssl.so.3)
   ```

   Después: revisar `.pacnew` que toquen i3/LightDM/TLP
   (`find /etc -name '*.pacnew'`), y **reiniciar** (kernel + `nvidia-dkms`).

2. **Instalar Plasma (grupo completo)**

   ```bash
   pacman -S --needed plasma openssl-3
   ```

   El grupo trae `plasma-login-manager` como dependencia, pero **no** toca el
   symlink `display-manager.service`: LightDM sigue mandando. Verificar:

   ```bash
   readlink -f /etc/systemd/system/display-manager.service   # -> lightdm.service
   ls /usr/share/wayland-sessions/                            # plasma.desktop
   ```

3. **Quitar el autologin** (si no, el greeter se salta y no hay elección)

   En `/etc/lightdm/lightdm.conf`, sección `[Seat:*]`:

   ```ini
   #autologin-user=manu343726
   user-session=i3
   ```

   `user-session=i3` se mantiene como sesión preseleccionada; Plasma se elige en
   el desplegable del greeter. La línea `autologin-user` de `[SeatDefaults]`
   (si existiera) también iría comentada.

4. **Verificar**

   ```bash
   lightdm --show-config | grep -E 'autologin|user-session'
   ls /usr/share/xsessions/ /usr/share/wayland-sessions/
   ```

## Efectos secundarios a domar

- **`powerdevil` vs TLP.** Powerdevil escribe `platform_profile` (igual que TLP,
  ver AGENTS.md regla 11). Si Plasma se queda en `power-saver`, el bug del 1 GHz
  vuelve. Tras el primer login en Plasma: Ajustes → Ahorro de energía → perfiles
  `performance` en AC y `power-saver` en batería (los mismos que TLP), o
  desactivar el cambio automático de perfil.
- **Primer login en Plasma**: tarda más (crea `~/.config/plasma*`, `kdeglobals`,
  `powerdevilrc`). KWallet puede pedir inicialización; se puede cancelar.
- **NVIDIA**: Plasma 6.8 es Wayland. Con el portátil en modo **Integrated**
  (AMD) va fino; en **Hybrid** KWin usará el iGPU salvo que se fuerce offload.
- **Llavero GNOME**: hoy LightDM loguea con autologin y `gkr-pam` no puede
  desbloquear el keyring; al pedir contraseña en el greeter se desbloquea solo.

## Panel en el monitor externo (Wayland)

Síntoma (2026-11-28/29): al encenderse la pantalla del portátil, **la barra se
iba a la interna** aunque `DP-2` fuese el primario.

Lo que **no** funciona (probado a fondo):

- Pin del panel por conector: `screenConnector` no existe en este build de
  Plasma 6.8 (`strings /usr/bin/plasmashell` → solo `lastScreen`).
- El `screen` del scripting de Plasma solo acepta un `int` (`Cannot assign
  QString to int`).
- Tocar prioridades: `kscreen-doctor output.X.priority.N` funciona (no está
  documentado) pero **no mueve el panel**.
- Apagar la interna: era una solución, pero apaga una pantalla que el dueño
  quiere encendida. Descartada.

Dato clave, medido con capturas: **el índice de plasmashell no es el "Screen N"
de KWin**. `qdbus6 org.kde.KWin /KWin supportInformation` dice `Screen 0 =
eDP-1`, pero con las dos pantallas encendidas el panel en `screen=1` aparece en
el **portátil** y en `screen=0` en el **externo** (orden alfabético por
conector: `DP-2` < `eDP-1`).

Lo que funciona: mover el panel con scripting, y automatizarlo porque KWin
mueve el panel por su cuenta cuando aparece una pantalla (el bug de siempre
`kde#356225`) y reescribe `lastScreen`:

- `~/.local/bin/display-primary-guard` +
  `~/.config/systemd/user/display-primary-guard.service` (habilitado en
  `graphical-session.target`). En cada cambio de layout (`stat` de
  `kwinoutputconfig.json`) o de tapa, si `DP-2` está conectado y el panel no
  está en el índice 0, ejecuta `panels()[0].screen = 0`. **No apaga ninguna
  pantalla.**
- Verificado 2026-11-29: `screen=1` → panel en el portátil; `screen=0` → panel en
  el externo, y aguanta apagar/encender `eDP-1`.

Comprobar:

```bash
qdbus6 org.kde.plasmashell /PlasmaShell org.kde.PlasmaShell.evaluateScript 'print(panels()[0].screen);'   # 0 = externo
journalctl -t display-primary-guard -n 5
```

Si algún día el externo se conecta por otro puerto (HDMI-1, etc.), el orden
alfabético cambia y `EXT`/el índice del guard habrá que ajustarlos.

## Perfiles de energía (equivalente al `$mod+Ctrl+p` de i3)

TLP sigue siendo la única fuente de verdad; `power-profiles-daemon` **no** está
instalado, así que Plasma no ofrece su propio selector de perfiles y
`platform_profile` lo escribe TLP (`tlpctl` → `tlp-pd` por D-Bus, sin root).

- `~/.local/bin/power-profile` ahora detecta la sesión: en KDE usa
  `zenity --list` (rofi es X11 y no encaja en Wayland) y en i3 sigue con el
  dmenu Monokai de siempre. Mismo comando en los dos mundos.
- Atajo `Meta+Ctrl+P`: `~/.local/share/applications/power-profile.desktop`
  (`X-KDE-GlobalAccel-CommandShortcut=true`) + entrada en
  `~/.config/kglobalshortcutsrc`:

  ```ini
  [services][power-profile.desktop]
  _k_friendly_name=Power Profile
  _launch=Meta+Ctrl+P,Meta+Ctrl+P,Power Profile
  ```

  En Plasma 6 el `org.kde.kglobalaccel` lo sirve `kwin_wayland` y los command
  shortcuts nuevos **solo se registran al reiniciar el compositor o al volver a
  entrar** (reiniciar `kwin_wayland` = cerrar la sesión). Por eso el atajo
  aparece tras el siguiente login; alternativa inmediata sin cerrar sesión:
  KRunner (`Alt+Espacio`) → `power-profile`.
- Ver el perfil actual en cualquier momento: `tlpctl get`.

## Cambiar de disposición de pantallas

El KCM de KScreen abre como ventana suelta con `kcmshell6 kcm_kscreen` (o
Ajustes → Pantallas y monitor). Plasma **no** le da ningún atajo por defecto.

Para tener lo mismo que en i3 (`$mod+Ctrl+s`), `~/.local/bin/screen-layout`
detecta la sesión: en KDE usa `kscreen-doctor` con un menú zenity (solo portátil
/ solo externo / ambas extendidas / ambas espejo) y en i3 sigue con rofi +
`dotfilesctl display`. El atajo `Meta+Ctrl+S` se declaró con el mismo mecanismo
que `power-profile` (`~/.local/share/applications/screen-layout.desktop` +
`[services][screen-layout.desktop]` en `kglobalshortcutsrc`), así que se activa
en el siguiente login; hasta entonces, KRunner (`Alt+Espacio`) → `screen-layout`.

En «ambas extendido» el guard del panel devuelve la barra al externo; en «solo
portátil» no actúa (el externo está apagado).

## Sudo del daemon en Plasma (2026-11-28)

Tras el cambio a Plasma, **todos** los `exec_run(sudo=true)` devolvían
`password prompt failed: authentication cancelled` sin mostrar ningún diálogo.

Causa: `~/.config/systemd/user/dotfilesd.service` fijaba a mano, para la sesión
X11 de i3:

```
Environment=DISPLAY=:0
Environment=XAUTHORITY=%h/.Xauthority
```

En Plasma/Wayland la sesión es `DISPLAY=:1`, `WAYLAND_DISPLAY=wayland-1` y
`XAUTHORITY=/run/user/1000/xauth_*`, así que el `zenity` del daemon no podía
conectar con ninguna pantalla y salía con error al instante (de ahí
"cancelled", no un timeout).

Arreglo: se quitan esas dos líneas y el daemon hereda el entorno del gestor de
usuario (`After=plasma-plasmashell.service` para que el entorno ya esté
importado). Para i3, `~/.xprofile` ejecuta
`systemctl --user import-environment DISPLAY XAUTHORITY`.

Comprobar: `tr '\0' '\n' < /proc/$(systemctl --user show dotfilesd -p MainPID --value)/environ | grep -E 'DISPLAY|XAUTHORITY'`
debe coincidir con `systemctl --user show-environment`.

## Terminal por defecto y fondo del bloqueo

- **Terminal**: `~/.config/kdeglobals` (lo que usan `KTerminalLauncherJob`,
  Dolphin, Kate y los menús "Abrir terminal"):

  ```ini
  [General]
  TerminalApplication=kitty
  TerminalService=kitty.desktop
  ```

  Equivalente GUI: Ajustes → Aplicaciones → Aplicaciones por defecto → Terminal.
  Ojo: un programa que haga `exec konsole` a pelo no pasa por aquí; para eso
  haría falta un shim en `~/.local/bin/konsole` → `exec kitty "$@"`.
- **Fondo de la pantalla de bloqueo** (independiente del escritorio):
  `kcmshell6 kcm_screenlocker` → botón «Configurar apariencia» → tipo de fondo e
  imagen. En `~/.config/kscreenlockerrc` (no existe hasta que se toca):

  ```ini
  [Greeter]
  WallpaperPlugin=org.kde.image

  [Greeter][Wallpaper][org.kde.image][General]
  Image=/ruta/a/imagen.jpg
  ```

  No confundir con `[Daemon]` del mismo fichero (tiempo de espera/autobloqueo).

## Capturas de pantalla (flameshot)

Flameshot es el capturador en las dos sesiones. En i3 arranca con
`exec --no-startup-id flameshot` y `Print`/`$mod+Print` están mapeados a
`flameshot full`/`flameshot gui`. En Plasma **no hay equivalente en
`plasma-meta`**, así que:

- `~/.config/autostart/flameshot.desktop` lo arranca al iniciar sesión (mismo
  binario, `Exec=/usr/bin/flameshot`), y su icono sale en la bandeja
  (StatusNotifier `flameshot`).
- Atajos: Plasma trae `Print` para Spectacle. Si se quieren los de i3, hay que
  crear un command shortcut (`flameshot gui`) como los de `power-profile`; no
  se hizo porque no se pidió.

## Reversión

- Restaurar el `lightdm.conf` original (backup en `/tmp/opencode/lightdm.conf.bak`,
  volátil; la copia de referencia es la de abajo).
- Quitar Plasma: `pacman -Rns plasma-desktop plasma-workspace kwin …` (mejor
  `pacman -Qqdt | grep -E '^(plasma|kde|kwin)'` para ver huérfanos antes).
- Con autologin restaurado, el arranque vuelve a ser directo a i3.

### `lightdm.conf` original (referencia)

```ini
[LightDM]
run-directory=/run/lightdm

[Seat:*]
greeter-session=lightdm-slick-greeter
user-session=i3
session-wrapper=/etc/lightdm/Xsession
autologin-user=manu343726
```
