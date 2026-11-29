# Minime

Minimal frontend for retro handhelds written in Go/ebiten:

- based on Alpine Linux. Single FAT32 partition that expands on first boot + read-only image file with the rootfs
- implements a custom libretro frontend
- designed for small rom collections (e.g. 30-50). All games present as a single list, no folders or filters. Romhacks and different versions of the same game get merged
- handles Wi-Fi and Bluetooth connections (audio+gamepads)
- supports OTA updates

TBD:

- rewind/fast forward/save states
- scraping
- fine tuning of BT features
- HDMI "big picture" mode
- dual SD card support
- webUI for uploading games
- performance optimizations
- actual UI design

Currently very early WIP.
