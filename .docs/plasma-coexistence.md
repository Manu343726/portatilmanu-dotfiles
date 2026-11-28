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
