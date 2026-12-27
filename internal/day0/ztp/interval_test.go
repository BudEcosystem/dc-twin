package ztp

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

// ZTP looks for its lease every interval, which the twin shortens; what fails is tried again
// only after retry, which it does not.
func TestLooksOftenAndRetriesSlowly(t *testing.T) {
	for _, tc := range []struct{ nos, option, good, bad string }{
		{"cumulus", "new_cumulus_provision_url", "#!/bin/sh\n# CUMULUS-AUTOPROVISIONING\nexit 0\n", "#!/bin/sh\n# CUMULUS-AUTOPROVISIONING\nexit 1\n"},
		{"sonic", "new_cumulus_provision_url", "#!/bin/sh\nexit 0\n", ""},
		{"sonic", "new_bootfile_name", `{"ztp": {}}`, "not JSON"},
	} {
		for _, ok := range []bool{true, false} {
			var asked atomic.Int32
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if asked.Add(1) == 1 && !ok {
					time.AfterFunc(500*time.Millisecond, cancel) // time for many more, were it to ask at once
				}
				switch {
				case ok:
					w.Write([]byte(tc.good))
				case tc.bad == "":
					http.NotFound(w, r)
				default:
					w.Write([]byte(tc.bad))
				}
			}))
			defer srv.Close()
			c, _ := testConfig(t)
			c.interval, c.window, c.retry = 5*time.Millisecond, time.Minute, time.Hour
			time.AfterFunc(100*time.Millisecond, func() { // the lease comes once ZTP is looking
				writeFile(t, c.dhcpEnv, "reason='BOUND'\nnew_ip_address='192.0.2.10'\n"+tc.option+"='"+srv.URL+"/z'\n", 0o644)
			})
			run(ctx, c, []string{"daemon", "--nos", tc.nos})
			if ctx.Err() != nil && ok {
				t.Errorf("%s, %s: the lease was not seen", tc.nos, tc.option)
			}
			if n := asked.Load(); n != 1 {
				t.Errorf("%s, %s, good %v: the server was asked %d times", tc.nos, tc.option, ok, n)
			}
		}
	}
}
