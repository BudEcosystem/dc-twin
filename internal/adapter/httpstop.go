package adapter

import (
	"context"
	"net/http"
	"sync"
	"time"
)

// StopGrace is how long the requests in flight get to finish when an adapter stops.
const StopGrace = 2 * time.Second

// stopParallel is how many servers StopServers shuts down at a time.
const stopParallel = 64

// StopServers shuts an adapter's HTTP servers down. The grace is one deadline for all of them, not
// one each: an estate has a server per BMC, and a client that holds a request open on every BMC
// would otherwise make the estate take the grace times the number of BMCs to go down. Connections
// still busy at the deadline are closed, so none outlives the estate it was made to.
func StopServers(servers []*http.Server, grace time.Duration) {
	ctx, cancel := context.WithTimeout(context.Background(), grace)
	defer cancel()
	slots := make(chan struct{}, stopParallel)
	var wg sync.WaitGroup
	for _, s := range servers {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			if s.Shutdown(ctx) != nil {
				_ = s.Close()
			}
		})
	}
	wg.Wait()
}
