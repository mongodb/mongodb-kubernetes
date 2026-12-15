package vaultwatcher

import (
	"context"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/event"
)

func TestSendEvent(t *testing.T) {
	t.Run("successful send", func(t *testing.T) {
		ctx := context.Background()
		watchChannel := make(chan event.GenericEvent)
		want := event.GenericEvent{}
		result := make(chan bool, 1)
		go func() {
			result <- sendEvent(ctx, watchChannel, want)
		}()
		got := <-watchChannel
		if got.Object != want.Object {
			t.Fatal("sendEvent sent an unexpected event")
		}
		if !<-result {
			t.Fatal("sendEvent returned false for successful send")
		}
	})

	t.Run("canceled send", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		watchChannel := make(chan event.GenericEvent)
		if sendEvent(ctx, watchChannel, event.GenericEvent{}) {
			t.Fatal("sendEvent returned true for canceled send")
		}
	})
}

func TestWaitForNextPollCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if waitForNextPoll(ctx) {
		t.Fatal("waitForNextPoll returned true for canceled context")
	}
}
