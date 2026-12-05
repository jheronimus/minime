# H700 U-Boot patches

Applied by `scripts/build-bootloader.sh` (any `*.patch` here) to U-Boot
`v2026.10` before building the LPDDR4 and LPDDR3 bootloaders.

- `0001-axp717-charge-only-boot.patch` — from ROCKNIX H700. With
  `CONFIG_AXP_DISABLE_BOOT_ON_POWERON`, an AXP717 detects a charger-only
  plug-in and stays in the off/charging state instead of powering on, while
  button power-on still works. Rebased for v2026.10 (`---help---` → `help`).
- `0002-sunxi-mmc-stabilization-delay.patch` — ROCKNIX Allwinner U-Boot
  series. Raises the post-reset MMC delay to 20 ms so slower SD cards are
  detected reliably.

The LPDDR3 `tpr6` fix that this board used to carry was mainlined in
v2026.10 (`mctl_phy_init()` now shifts `tpr6` by 16), so the patch is gone.
