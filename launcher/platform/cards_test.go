package platform

import "testing"

func TestNewCardManagerUsesInitramfsDataCardMountpoint(t *testing.T) {
	manager := NewCardManager(t.TempDir())
	if manager.root != "/mnt/sdcard2" {
		t.Fatalf("data card root = %q, want /mnt/sdcard2", manager.root)
	}
}
