package netsim

import "sync"

// routedQueue is how many packets from a site network a guest's port holds while its cable is
// busy. It has to hold what a guest's downloads have in flight, or a guest that is only slow
// loses packets it would have taken; it takes memory for the packets in it, about 24 MB when a
// guest stops reading in the middle of large downloads, and none otherwise.
const routedQueue = 16384

// egress is a port's queue of routed packets. One router interface serves every guest of a site
// network (uplink.go), and a write to a cable waits while the guest does not read (a paused or
// stuck VM, a full virtio ring): the interface only puts packets here, and a full queue drops,
// as a switch's does, so one guest's port never stops the others'.
type egress struct {
	mu      sync.Mutex
	q       [][]byte
	writing bool // a drain runs
}

// put queues a frame, in order, or reports that the queue is full.
func (e *egress) put(f []byte, write func([]byte), closed <-chan struct{}) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.q) >= routedQueue {
		return false
	}
	e.q = append(e.q, f)
	if !e.writing {
		e.writing = true
		go e.drain(write, closed)
	}
	return true
}

// drain writes what is queued until nothing is, or the port closes.
func (e *egress) drain(write func([]byte), closed <-chan struct{}) {
	for {
		e.mu.Lock()
		select {
		case <-closed:
			e.q = nil
		default:
		}
		if len(e.q) == 0 {
			e.q, e.writing = nil, false
			e.mu.Unlock()
			return
		}
		f := e.q[0]
		e.q[0] = nil
		e.q = e.q[1:]
		e.mu.Unlock()
		write(f)
	}
}
