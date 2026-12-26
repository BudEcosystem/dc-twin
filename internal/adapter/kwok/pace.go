package kwok

import (
	"context"
	"math"
	"net/http"
	"sync"
	"time"

	"golang.org/x/time/rate"
	"k8s.io/client-go/util/flowcontrol"
)

const (
	baseQPS     = 100 // what the adapter sends any API server without asking how it is doing
	floorQPS    = 25  // what registration falls back to, leaving a struggling server to renewals
	maxNodeQPS  = 1000
	nodeBurst   = 200
	baseWorkers = 16 // requests in flight at the base rate
	maxWorkers  = 32

	paceWindow = 500 * time.Millisecond
	paceIdle   = 5 * time.Second
	paceSlack  = 50 * time.Millisecond
)

// pace is the rate limit of the client that registers nodes and posts their status. It starts at
// the base rate and is raised, up to a ceiling the number of hosts sets, only while the API
// server keeps up: a 429, a server error, a failed connection or answers that have become slow
// halve it. It watches the renewals' answers too, so registering gives way to them. An estate
// whose ceiling is the base rate is never paced: it sends at the base rate.
//
// Both rates are per twin, so this cannot see what a server's other clients need except through
// the answers it gets.
type pace struct {
	lim     *rate.Limiter
	ceiling float64

	mu       sync.Mutex
	steady   bool // the server has pushed back once: raise the rate in steps, no longer doubling
	lastSend time.Time
	// this window's answers
	since   time.Time
	answers int
	sent    int
	total   time.Duration
	refused bool
	best    time.Duration // the lowest mean answer time of any window
}

var _ flowcontrol.RateLimiter = (*pace)(nil)

func newPace(hosts int) *pace {
	return &pace{lim: rate.NewLimiter(baseQPS, nodeBurst), ceiling: float64(min(max(hosts, baseQPS), maxNodeQPS)), best: math.MaxInt64}
}

// Wait is where every request of the paced client passes. After a quiet spell the rate starts
// from the base again: what the server could take then says little about now.
func (p *pace) Wait(ctx context.Context) error {
	p.mu.Lock()
	now := time.Now()
	if !p.lastSend.IsZero() && now.Sub(p.lastSend) > paceIdle {
		p.lim.SetLimit(baseQPS)
		p.steady = false
	}
	p.lastSend = now
	p.sent++
	p.mu.Unlock()
	return p.lim.Wait(ctx)
}

func (p *pace) TryAccept() bool { return p.lim.Allow() }
func (p *pace) Accept()         { _ = p.Wait(context.Background()) }
func (p *pace) Stop()           {}
func (p *pace) QPS() float32    { return float32(p.lim.Limit()) }

// workers is how many hosts are written at once: the base number, and more only as the rate
// rises, so a slow server does not collect more waiting requests than at the base rate.
func (p *pace) workers() int {
	return min(max(int(p.lim.Limit())/8, baseWorkers), maxWorkers)
}

// answered takes one answer into account and, once a window, moves the rate.
func (p *pace) answered(now time.Time, took time.Duration, refused bool) {
	if p.ceiling <= baseQPS {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.since.IsZero() {
		p.since = now
	}
	p.answers++
	p.total += took
	p.refused = p.refused || refused
	span := now.Sub(p.since)
	if span < paceWindow {
		return
	}
	mean, qps := p.total/time.Duration(p.answers), float64(p.lim.Limit())
	switch {
	case p.refused || p.best < math.MaxInt64 && mean > 2*p.best+paceSlack:
		p.steady = true
		p.lim.SetLimit(rate.Limit(max(qps/2, floorQPS)))
	case float64(p.sent) < qps*span.Seconds()/2:
		// The limit was not what held the requests back, so these answers say nothing about more.
	case p.steady:
		p.lim.SetLimit(rate.Limit(min(qps+p.ceiling/10, p.ceiling)))
	default:
		p.lim.SetLimit(rate.Limit(min(qps*2, p.ceiling)))
	}
	if !p.refused {
		p.best = min(p.best, mean)
	}
	p.since, p.answers, p.sent, p.total, p.refused = now, 0, 0, 0, false
}

// watch is a client's transport that reports each answer to p.
func (p *pace) watch(next http.RoundTripper) http.RoundTripper {
	return roundTripper(func(r *http.Request) (*http.Response, error) {
		t0 := time.Now()
		resp, err := next.RoundTrip(r)
		if r.Context().Err() != context.Canceled {
			now := time.Now()
			p.answered(now, now.Sub(t0), err != nil || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500)
		}
		return resp, err
	})
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// leaseLimits bounds lease renewals, which have a client of their own, as a kubelet's heartbeat
// has, so that no amount of registering can hold them up. A round that fits in one burst is sent
// as one; a larger one is spread evenly over most of the renewal interval. The rate follows the
// hosts without a ceiling: it is a quarter more than their kubelets would send between them, and
// below that healthy nodes' leases would lapse. The workers keep it up at 250 ms an answer.
func leaseLimits(hosts int) (qps float32, burst, workers int) {
	burst = nodeBurst
	if hosts > burst {
		burst = baseWorkers
	}
	return max(baseQPS, 1.25*float32(hosts)/float32(renewInterval.Seconds())), burst, max(baseWorkers, hosts/32)
}
