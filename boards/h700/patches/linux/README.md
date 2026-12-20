# Linux Kernel Patches for H700 Handhelds

These patches are applied to the mainline Linux kernel (pinned to `7.3.8` by `aports/tinykernel/APKBUILD`) during both the Alpine and Buildroot compilation processes.

## Source Reference
The hardware and board support patches are sourced from the **[ROCKNIX/distribution](https://github.com/ROCKNIX/distribution)** project.

## 7.3.x Audit
All patches in this directory apply to the 7.3.8 tarball strictly (fuzz 0);
the 7.3.8 bump needed no rebasing.
`0005`, `0006` and the old `0008`/`0009` PWM pair were re-synced from
ROCKNIX's current H700 series: the HDMI-LCD series dropped its now-mainlined
SRAM binding hunk and two stale contexts were rebased; `0006` was rebased for
the moved comment block; and the PWM work is the v8 mainline submission
(`pwm-sun8i.c`, `CONFIG_PWM_SUN8I`) replacing the out-of-tree `pwm-sun20i.c`
driver plus its separate DTS node. ROCKNIX's suspend/power, second-SD, RTC and
UART5/RGB-LED patches are imported as `0026`–`0038`; only the Rocknix joypad,
force-feedback and dt-id patches are omitted. See the
[manifest](../../../kernel-patch-manifest).

### Upstream Build System References
For future audits, the following upstream files define how kernel patches are mapped, versioned, and applied:
- **Project Overrides**: [projects/ROCKNIX/packages/linux/package.mk](https://github.com/ROCKNIX/distribution/blob/next/projects/ROCKNIX/packages/linux/package.mk) (defines the kernel version and patch subdirectories)
- **Patch Engine**: [scripts/unpack](https://github.com/ROCKNIX/distribution/blob/next/scripts/unpack) (executes the directory traversal and patch applications)

---

## Manual Corrections
One patch from the original Rocknix collection had to be manually corrected to apply cleanly under Buildroot's strict `--fuzz=0` requirement:
1. **[0018-rg35xx-2024-enable-usb-otg.patch](0018-rg35xx-2024-enable-usb-otg.patch)** (Originally Rocknix `0152-rg35xx-2024-enable-usb-otg.patch`): Corrected empty context line space discrepancies.

## Upstream Tracking
The per-patch upstream status (which patches can be dropped as their content lands in mainline) is tracked in the kernel-patch manifest at [`minime/build/kernel-patch-manifest`](../../../build/kernel-patch-manifest) — the single source of truth for patch triage.

## Omitted Patches
The following patches from Rocknix's `H700` device package were omitted:
- **`0140-rg35xx-2024-use-rocknix-joypad-driver.patch`**: Omitted in favor of the standard mainline kernel input subsystems. Analog sticks on multiplexed-ADC devices (like RG35XX-H) are supported natively using built-in Linux drivers (`CONFIG_JOYSTICK_ADC`, `CONFIG_IIO_MUX`, `CONFIG_MUX_GPIO`, and `CONFIG_MULTIPLEXER`), which are enabled in our kernel configuration fragment.
- **`0144-Update-sun50i-h700-anbernic-rg35xx-h.dts.patch`**: Omitted as it modifies config for the out-of-tree Rocknix joypad driver.
- **`0150-add-forcefeedback.patch`**: Omitted as rumble support is not needed for the minimal baseline image.
- **`0203-sound-soc-Add-sunxi_v2-for-h616-ahub.patch.disabled`**: Originally omitted as it is disabled upstream in Rocknix. It is now imported as [0039-asoc-sunxi-v2-ahub-hdmi-audio.patch](0039-asoc-sunxi-v2-ahub-hdmi-audio.patch), ported to 7.3.8: `0023` enables the H616 audio-hub DT nodes, and without this driver nothing binds them, leaving the board with no HDMI sound card at all. Mainline has no H616 route — no I2S node, no `CLK_I2S*` id, no gate in the CCU driver — so the vendor driver is the only option. The port drops the removed `linux/of_gpio.h` include and replaces `snd_soc_kcontrol_component()` with `snd_kcontrol_chip()`; see the manifest entry for details.
