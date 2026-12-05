# H700 U-Boot patches

Applied by `scripts/build-bootloader.sh` (any `*.patch` here) to U-Boot
`v2026.01` before building the LPDDR4 and LPDDR3 bootloaders.

- `0001-dram-h616-lpddr3-tpr6.patch` — from ROCKNIX H700
  (`projects/ROCKNIX/devices/H700/packages/u-boot-DDR3`); fixes the LPDDR3
  `tpr6` parameter shift.
- `0002-axp717-charge-only-boot.patch` — from ROCKNIX H700; with
  `CONFIG_AXP_DISABLE_BOOT_ON_POWERON`, a charger-only plug-in keeps the
  device in the off/charging state instead of powering it on.
- `0003-sunxi-mmc-stabilization-delay.patch` — ROCKNIX Allwinner U-Boot
  series; raises the post-reset MMC delay to 20 ms so slower SD cards are
  detected reliably.
