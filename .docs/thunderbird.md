# Thunderbird — instalación única, autostart y bandeja

Una sola instalación, la nativa de pacman (`extra/thunderbird`). El flatpak
`org.mozilla.thunderbird` se desinstaló el **2026-11-28**; el perfil que usaba se
migró a `~/.thunderbird` y su copia original se conserva en
`~/.var/app/org.mozilla.thunderbird` (se puede borrar cuando todo esté
verificado).

## Cómo quedaron los dos "Thunderbird" (28-11-2026)

Se instalaron los dos el mismo día y solo el flatpak llegó a usarse de verdad:

| | Nativo | Flatpak |
|---|---|---|
| Paquete | `extra/thunderbird 160.0-1` | `org.mozilla.thunderbird 161.0` (flathub) |
| Perfil | no tenía (`~/.thunderbird` no existía) | 2 cuentas Gmail, 165 MB en `~/.var/app/.../.thunderbird` |

La migración requirió un ajuste: el flatpak era **161** y el nativo **160**, así
que el perfil bloqueaba el arranque con *"This profile was last used with a newer
version of this application"*. Se reescribió `compatibility.ini`
(`LastVersion=160.0`, `LastPlatformDir=/usr/lib/thunderbird`) y Thunderbird lo
regeneró solo al arrancar. El perfil real está en
`~/.thunderbird/55gh6v6x.default-release`.

Si alguna vez hay que volver atrás, basta reinstalar el flatpak y apuntar a
`~/.var/app/org.mozilla.thunderbird`; el original quedó intacto.

## Bandeja (tray) y arranque automático

El icono de bandeja de Thunderbird es un **StatusNotifierItem (SNI)**. En
Linux la UI solo expone las prefs en Windows, pero el binario las respeta:

| Pref | Valor | Efecto |
|---|---|---|
| `mail.biff.show_tray_icon_always` | `true` | **crea el icono siempre** (sin esto solo aparece con correo sin leer) |
| `mail.closeToTray` | `true` | cerrar la ventana la oculta a la bandeja en vez de salir |
| `mail.closeToTray.startInTray` | `true` | arranca oculto, solo con icono en la bandeja |
| `mail.biff.show_alert` / `mail.biff.use_system_alert` | `true` | avisos de correo nuevo por el demonio de notificaciones (libnotify) |

**Trampa:** `startInTray` oculta la ventana sin comprobar que exista bandeja. Sin
`show_tray_icon_always` la app se queda corriendo **invisible** y sin icono (pasó
al probarlo). Las tres prefs van juntas.

Autostart XDG en `~/.config/autostart/thunderbird.desktop` (versionado en este
repo). Plasma lo arranca vía el generador `systemd-xdg-autostart`
(`app-thunderbird@autostart.service`); tras crear el `.desktop` hace falta
`systemctl --user daemon-reload`.

## KDE Plasma (Wayland)

Plasma habla SNI de forma nativa: el icono aparece en la bandeja del panel con el
contador de no leídos (`99+` si hay muchos). No hace falta nada más.

## i3 (X11)

i3bar **solo** entiende XEmbed, así que hacen falta dos piezas (ya en
`~/.i3/config` y en `extra/snixembed`, instalado el 28-11-2026):

```
exec --no-startup-id snixembed --fork
exec --no-startup-id pgrep -x thunderbird >/dev/null || thunderbird
...
	tray_output primary
```

`snixembed` se registra como `org.kde.StatusNotifierWatcher` y republica los
items SNI como iconos XEmbed dentro del systray de i3bar. Si en la sesión i3 ya
hubiera un watcher (p. ej. `kded6` arrancado por alguna app de KDE), `snixembed`
sale con *"could not acquire watcher name"* y el icono no se vería: en ese caso
hay que parar `kded6` o usar Plasma.

En i3 el systray también muestra los applets XEmbed que ya arrancaba el config
(`nm-applet`, `blueman-applet`, `pasystray`, `clipit`, `pamac-tray`).

## Verificación

```
busctl --user get-property org.kde.StatusNotifierWatcher /StatusNotifierWatcher \
    org.kde.StatusNotifierWatcher RegisteredStatusNotifierItems
```

Debe listar `<algo>/StatusNotifierItem` mientras Thunderbird corre. En Plasma el
icono se ve en el panel; en i3, en el extremo derecho de i3bar.
