# minimē

![](.assets/system1.png)

A frontend for retro handhelds written in Go/ebiten inspired by "mini" consoles (think NES Classic or Turbografx-16 Mini). The goal is to do few things, but do them well — minime aims to be an appliance firmware rather than a full OS.

## Features

### The base image is very small and simple.  
  
Minimē built using [Alpine Linux](https://www.alpinelinux.org/) with kernel and uboot patches imported from [Rocknix]()https://rocknix.org/. Full rebuild takes under 40 minutes, most rebuilds take less than 3 minutes. The downside is that it uses the musl libc library. So it probably will never support Portmaster or closed source emulators like Drastic or Pico-8. SeedlessDS may be integrated later.  
  
It's a single FAT32 partition that holds a small compressed system image. This ensures very small (<200 MB) updates and maximum space for user roms.
  
### Custom libretro frontend

Similar to [MinU's](https://github.com/shauninman/MinUI) minarch. Can handle rewind PSX on a standard RG 35xxSP with 1GB RAM (512MB not tested) thanks to lz4 compression, modeled after the work in [NextUI](https://nextui.loveretro.games/).

### Minimal UI

Minimē is designed for small romsets (30-50 games). There are no filters, playlists or folders — all games are a single list, so you can jump into any game as fast as possible. Each game is automatically scraped (user credentials required) via screenscraper into a grid view inspired by the [Elementarial](https://github.com/mluizvitor/es-theme-elementerial) theme for EmulationStation.

Romhacks are grouped together with the main game. In order for this to work, the romhack for game like "Gamename (Region).zip" needs to be called "Gamename (Region) (Romhack name).zip". In order to select the version you want to play, press select on the game in the game browser. User set emulation settings apply to all versions of the same game, save states are not shared.

### Other features

- Proper sleep mode imported from Rocknix.
- Supports Bluetooth: gamepads and headphones.
- Supports big picture mode via HDMI (UI needs refinement).
- Automatically backs up settings to the second SD card. Quick restore on reflashes. Does not include save states.  

  
### Planned  
  
- WebUI with access point support. Minimē is meant for small romsets, so it should be easy to upload new games on the go (e.g. from a smartphone). Currently FTP is supported.
- More emulator cores built. SeedlessDS and Yabadabadoo integration.

## Current status

The firmware is being developed and tested on an Anbernic RG 35xxSP (v1, 1GB DDR4). Anbernic RG Arc support is planned.

Currently very WIP. It's mostly feature complete, the remaining work is code cleanup, UI polish and performance optimizations.
