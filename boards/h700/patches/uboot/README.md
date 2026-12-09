# H700 U-Boot patches

Applied by `scripts/build-bootloader.sh` (any `*.patch` here) to U-Boot
`v2026.10` before building the LPDDR4 and LPDDR3 bootloaders.

- `0002-sunxi-mmc-stabilization-delay.patch` — ROCKNIX Allwinner U-Boot
  series. Raises the post-reset MMC delay to 20 ms so slower SD cards are
  detected reliably.

Charger plug-ins deliberately do **not** power off in U-Boot. The device boots
all the way into the initramfs, which reads the PMIC power-on cause and shows
the charging screen there; powering off in the bootloader would prevent that
screen from ever appearing. This is why `CONFIG_AXP_DISABLE_BOOT_ON_POWERON`
is not set in `bootloader/h700/config/*.defconfig`.

The LPDDR3 `tpr6` fix that this board used to carry was mainlined in
v2026.10 (`mctl_phy_init()` now shifts `tpr6` by 16), so the patch is gone.
