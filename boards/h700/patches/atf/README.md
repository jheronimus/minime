# H700 ATF patches

Applied by `scripts/build-bootloader.sh` (any `*.patch` here) to Trusted
Firmware-A `v2.12.0` before building BL31.

- `0001-sunxi-Don-t-enable-referenced-regulators.patch` — ROCKNIX
  `projects/Allwinner/patches/atf`; do not turn on regulators that the
  device tree merely references.
- `0002-allwinner-h616-psci-system-suspend.patch` — from kailashrs'
  `H700_rocknix_enhancement` via ROCKNIX
  (`projects/ROCKNIX/packages/tools/atf/patches/H700`). Adds PSCI
  `SYSTEM_SUSPEND`: BL31 copies the suspend stub into SRAM A1, runs it with
  the MMU off, and returns through the warm-boot path. BL31 embeds both DRAM
  variants and selects the one matching the board at boot; if neither
  matches, `mem` is left unavailable rather than hanging.
