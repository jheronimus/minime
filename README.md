# minimē

A frontend for retro handhelds written in Go/ebiten inspired by "mini" consoles (think NES Classic or Turbografx-16 Mini). The goal is to do few things, but do them well — minime aims to be an appliance firmware rather than a full OS.

Minimē is designed for small romsets (30-50 games). There are no filters, playlists or folders — all games are a single list, so you can jump into any game as fast as possible.

Minimē also implements a custom libretro runner, similar to minarch/picoarch in spirit. It allows most games to run near-instant, and also handle rewind even for PSX on H700 devices (only tested with 1GB, 512MB will probably not work).

The system is based on Alpine Linux. The boot card is a single FAT32 partition that expands on first boot, and the rootfs is a read-only image on it. This set up allows very simple OTA updates, and the whole system usually rebuilds in 3-4 minutes on Github. Uses mainline kernel, but BSP might be attempted in the future for better power management.

A second SD card can be used as a data card: ROMs may live on either card and are shown as one list, and each game keeps its saves and scraped art on the card its ROM is on. Settings are mirrored onto the data card, so reflashing the boot card can restore Wi-Fi, Bluetooth and the ScreenScraper account from it. The data card is never bootable.

TBD:

- Bluetooth audio and gamepads
- HDMI "big picture" mode
- webUI for uploading games
- performance optimizations
- power management improvements
- boot speed improvements (currently about 10 seconds)

Currently very early WIP.
