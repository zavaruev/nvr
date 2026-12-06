package nats

import (
	"context"
	"testing"
	"time"
)

func TestFaceAnalyzeRequestHasADeadline(t *testing.T) {
	ctx, cancel := withAnalyzeTimeout(context.Background())
	defer cancel()
	deadline, ok := ctx.Deadline()
	if !ok {
		t.Fatal("analyze request must have a deadline")
	}
	if until := time.Until(deadline); until <= 0 || until > FaceAnalyzeTimeout {
		t.Fatalf("deadline is out of range: %s", until)
	}
}
