# H700 bootloader

The H700 image does not build its bootloader during the image build. It stages
the committed blobs in `out/`:

| File | DRAM |
| --- | --- |
| `u-boot-sunxi-with-spl.bin` | LPDDR4 |
| `u-boot-sunxi-with-spl-ddr3.bin` | LPDDR3 fallback |

`initramfs-init.sh` swaps in the DDR3 blob only when `vdd-dram` measures
1200 mV.

## Rebuilding

Either run `task bootloader BOARD=h700`, or dispatch the manual
**Build bootloaders** workflow and let it commit the rebuilt blobs back to
`out/`. The script clones and builds from source, so no U-Boot toolchain is
needed for ordinary image builds.

Any change to `config/*.defconfig` or to `boards/h700/patches/uboot/` needs
these blobs rebuilt. The OTA update package only carries `.minime/*` files, not
the U-Boot at SD offset 8K, so a bootloader change reaches a device only by
flashing a new raw image.

Pinned versions:

- U-Boot `v2026.10` — the version the suspend stub and the DRAM resume
  patch target.
- TF-A `v2.12.0` — the H700 PSCI `SYSTEM_SUSPEND` patch is against this tag.

## Suspend

`../boards/h700/patches/atf/0002-allwinner-h616-psci-system-suspend.patch`
teaches BL31 to run an SRAM stub for PSCI `SYSTEM_SUSPEND`, and
`../boards/h700/patches/atf/0001-sunxi-Don-t-enable-referenced-regulators.patch`
is the project-wide Allwinner regulator fix.

`suspend-stub/` is `MagnominusGit/h700-suspend-stub` at
`712653d11230b2450061ddb8e25f31e072da7a48`. It compiles U-Boot's H616 DRAM
driver (with `dram-resume.patch` applied to a private copy) into a small
AArch64 program that puts DRAM into self-refresh, gates clocks and waits for
wake. BL31 embeds both DRAM variants and picks the one matching the running
board at boot; when neither matches, `mem` stays unavailable instead of
hanging.

Kernel-side suspend support lives in `boards/h700/patches/linux/` (display,
audio, USB, pinctrl and PLL gating plus the 480 MHz suspend OPP). The
bootloader is what makes the transition reachable at all.

## U-Boot patches

Applied from `boards/h700/patches/uboot/`:

- `0002-sunxi-mmc-stabilization-delay.patch` — 20 ms post-reset delay for SD
  cards that need longer to stabilise.

`CONFIG_AXP_DISABLE_BOOT_ON_POWERON` is intentionally not set: a charger
plug-in must reach the initramfs, which draws the charging screen and waits
for the power key instead of powering off inside U-Boot.

The LPDDR3 `tpr6` fix is no longer carried: v2026.10 mainlined it.
