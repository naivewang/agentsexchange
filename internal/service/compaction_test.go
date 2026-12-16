package service

import (
	"strings"
	"testing"
)

func TestCompactionSplitBelowMinimum(t *testing.T) {
	// keep(6000) + minCompactOld(2000): at or below this there is nothing
	// worth compacting; just above it there is.
	if _, _, ok := compactionSplit(strings.Repeat("x", 8000), 6000); ok {
		t.Fatal("expected ok=false at keep+minCompactOld")
	}
	if _, _, ok := compactionSplit(strings.Repeat("x", 8001), 6000); !ok {
		t.Fatal("expected ok=true just above keep+minCompactOld")
	}
}

func TestCompactionSplitKeepsRecentTailVerbatim(t *testing.T) {
	oldPart := strings.Repeat("a", 9990) + "\n"
	tail := strings.Repeat("b", 6000)
	old, kept, ok := compactionSplit(oldPart+tail, 6000)
	if !ok {
		t.Fatal("expected ok")
	}
	if kept != tail {
		t.Fatalf("kept tail mismatch (%d vs %d chars)", len(kept), len(tail))
	}
	if old != oldPart {
		t.Fatal("old part mismatch")
	}
}

func TestCompactionSplitSnapsToLineStart(t *testing.T) {
	body := strings.Repeat("a", 15000) + "\n" + strings.Repeat("z", 3000) + "\n" + strings.Repeat("y", 3050)
	old, kept, ok := compactionSplit(body, 6000)
	if !ok {
		t.Fatal("expected ok")
	}
	if kept != strings.Repeat("y", 3050) {
		t.Fatal("kept part should start at the line boundary after the snap")
	}
	if !strings.HasSuffix(old, "\n") {
		t.Fatal("old part should end at a line boundary")
	}
}

func TestCompactionSplitWhitespaceOldPartRejected(t *testing.T) {
	body := strings.Repeat(" ", 5000) + "\n" + strings.Repeat("b", 7000)
	if _, _, ok := compactionSplit(body, 6000); ok {
		t.Fatal("expected ok=false when the older part is mostly whitespace")
	}
}
