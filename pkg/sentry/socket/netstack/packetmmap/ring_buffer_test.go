// Copyright 2026 The gVisor Authors.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package packetmmap

import (
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/hostarch"
	"gvisor.dev/gvisor/pkg/sentry/contexttest"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/packet"
	"gvisor.dev/gvisor/pkg/waiter"
)

func TestRingAlwaysWritten(t *testing.T) {
	ctx := contexttest.Context(t)
	s := stack.New(stack.Options{})
	defer s.Destroy()
	ep := packet.NewEndpoint(s, true, 0, &waiter.Queue{})
	defer ep.Close()
	pep := ep.(stack.MappablePacketEndpoint)
	var m Endpoint
	size := uint32(hostarch.PageSize)
	if err := m.Init(ctx, pep.GetPacketMMapOpts(&tcpip.TpacketReq{
		TpBlockSize: size, TpBlockNr: 1, TpFrameSize: size / 2, TpFrameNr: 2,
	}, true)); err != nil {
		t.Fatal(err)
	}
	pep.SetPacketMMapEndpoint(&m)
	mf := m.rxRingBuffer.mf
	deliver := func(want uint32) {
		t.Helper()
		pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{})
		defer pkt.DecRef()
		pkt.PktType = tcpip.PacketHost
		pep.HandlePacket(1, 0, pkt)
		if got := m.received.Load(); got != want {
			t.Fatalf("received %d packets, want %d", got, want)
		}
	}
	// Even the first packet after restore may arrive during the cut.
	mf.PauseAsyncWrites()
	deliver(0)
	mf.ResumeAsyncWrites()
	deliver(1)
	id, _, err := mf.StartWriteTracking(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	defer mf.StopWriteTracking(id)
	for i := 0; i < 2; i++ {
		s, err := mf.CollectWrites(id)
		if err != nil || len(s.Written) != 1 {
			t.Errorf("round %d: got %v, %v, want one ring", i, s, err)
		}
	}
	mf.PauseAsyncWrites()
	deliver(1)
	mf.ResumeAsyncWrites()
	deliver(2)
}

type blockedRing struct {
	Endpoint
	entered, release chan struct{}
}

func (r *blockedRing) HandlePacket(tcpip.NICID, tcpip.NetworkProtocolNumber, *stack.PacketBuffer) bool {
	close(r.entered)
	<-r.release
	return true
}

func TestDrainPacketMMap(t *testing.T) {
	s := stack.New(stack.Options{})
	defer s.Destroy()
	ep := packet.NewEndpoint(s, true, 0, &waiter.Queue{})
	defer ep.Close()
	pep := ep.(stack.MappablePacketEndpoint)
	ring := &blockedRing{entered: make(chan struct{}), release: make(chan struct{})}
	pep.SetPacketMMapEndpoint(ring)
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{})
	defer pkt.DecRef()
	delivered := make(chan struct{})
	go func() {
		pep.HandlePacket(1, 0, pkt)
		close(delivered)
	}()
	<-ring.entered
	started, drained := make(chan struct{}), make(chan struct{})
	go func() {
		close(started)
		pep.DrainPacketMMap()
		close(drained)
	}()
	<-started
	select {
	case <-drained:
		t.Error("drain completed during packet delivery")
	case <-time.After(20 * time.Millisecond):
	}
	close(ring.release)
	<-delivered
	<-drained
}
