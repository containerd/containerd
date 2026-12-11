package server

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestClaimStopSignal(t *testing.T) {
	for _, test := range []struct {
		desc       string
		initial    uint32
		change     uint32 // value stored after 30ms when delayed is set
		delayed    bool
		stopped    bool
		ctxTimeout time.Duration
		expect     bool
		expectFlag uint32
	}{
		{desc: "already sent", initial: stopSignalSent, ctxTimeout: time.Minute, expectFlag: stopSignalSent},
		{desc: "unsent is taken", initial: stopSignalUnsent, ctxTimeout: time.Minute, expect: true, expectFlag: stopSignalReserved},
		{desc: "reservation given up is taken over", initial: stopSignalReserved, delayed: true, change: stopSignalUnsent, ctxTimeout: time.Minute, expect: true, expectFlag: stopSignalReserved},
		{desc: "reservation turns into sent", initial: stopSignalReserved, delayed: true, change: stopSignalSent, ctxTimeout: time.Minute, expectFlag: stopSignalSent},
		{desc: "reservation never released", initial: stopSignalReserved, ctxTimeout: 80 * time.Millisecond, expectFlag: stopSignalReserved},
		{desc: "container stopped", initial: stopSignalReserved, stopped: true, ctxTimeout: time.Minute, expectFlag: stopSignalReserved},
	} {
		t.Run(test.desc, func(t *testing.T) {
			flag := new(uint32)
			atomic.StoreUint32(flag, test.initial)
			stopped := make(chan struct{})
			if test.stopped {
				close(stopped)
			}
			if test.delayed {
				time.AfterFunc(30*time.Millisecond, func() { atomic.StoreUint32(flag, test.change) })
			}
			ctx, cancel := context.WithTimeout(context.Background(), test.ctxTimeout)
			defer cancel()
			assert.Equal(t, test.expect, claimStopSignal(ctx, flag, stopped, 5*time.Millisecond))
			assert.Equal(t, test.expectFlag, atomic.LoadUint32(flag))
		})
	}
}
