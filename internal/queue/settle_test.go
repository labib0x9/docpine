package queue

import (
	"context"
	"errors"
	"testing"
)

type recordingAck struct {
	acked   bool
	nacked  bool
	requeue bool
}

func (r *recordingAck) Ack(bool) error { r.acked = true; return nil }
func (r *recordingAck) Nack(_ bool, requeue bool) error {
	r.nacked, r.requeue = true, requeue
	return nil
}

func TestSettlePolicy(t *testing.T) {
	failing := func(context.Context, int64) error { return errors.New("db down") }
	ok := func(context.Context, int64) error { return nil }
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()

	cases := []struct {
		name        string
		ctx         context.Context
		body        string
		redelivered bool
		handle      Handler
		wantAck     bool
		wantRequeue bool
	}{
		{"success acks", context.Background(), `{"run_id":1}`, false, ok, true, false},
		{"malformed is dropped", context.Background(), `nope`, false, ok, false, false},
		{"zero run id is dropped", context.Background(), `{"run_id":0}`, false, ok, false, false},
		{"first failure requeues", context.Background(), `{"run_id":1}`, false, failing, false, true},
		{"second failure drops", context.Background(), `{"run_id":1}`, true, failing, false, false},
		{"shutdown always requeues", cancelled, `{"run_id":1}`, true, failing, false, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ack := &recordingAck{}
			settle(tc.ctx, ack, []byte(tc.body), tc.redelivered, tc.handle)
			if ack.acked != tc.wantAck {
				t.Fatalf("acked = %v; want %v", ack.acked, tc.wantAck)
			}
			if !tc.wantAck && (!ack.nacked || ack.requeue != tc.wantRequeue) {
				t.Fatalf("nacked=%v requeue=%v; want requeue=%v", ack.nacked, ack.requeue, tc.wantRequeue)
			}
		})
	}
}
