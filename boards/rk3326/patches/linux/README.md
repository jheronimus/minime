# Linux Kernel Patches for RK3326 Handhelds

These patches are applied to the mainline Linux kernel (pinned to `7.3.7` by `aports/tinykernel/APKBUILD`) during both the Alpine and Buildroot compilation processes.

**Status:** this fork's `tinykernel` APKBUILD rejects `DTB_BOARD=rk3326`, so this
series is intentionally not built. The whole series, including
`0001-panel-updates`, has been rebased to apply strictly to 7.3.7 so it is ready
if the board is ever re-enabled. See the
[manifest](../../../kernel-patch-manifest).

## Source Reference
The hardware and board support patches are sourced from the **[ROCKNIX/distribution](https://github.com/ROCKNIX/distribution)** project.

### Upstream Build System References
For future audits, the following upstream files define how kernel patches are mapped, versioned, and applied:
- **Project Overrides**: [projects/ROCKNIX/packages/linux/package.mk](https://github.com/ROCKNIX/distribution/blob/next/projects/ROCKNIX/packages/linux/package.mk) (defines the kernel version and patch subdirectories)
- **Patch Engine**: [scripts/unpack](https://github.com/ROCKNIX/distribution/blob/next/scripts/unpack) (executes the directory traversal and patch applications)

---

## Active Patches
All imported patches are applied exactly as they are configured in Rocknix's RK3326 build, enabling standard screen panel timings, unique GPIO guidelines, Realtek SDIO Wi-Fi, and standard USB configurations for Anbernic RG351 devices.
