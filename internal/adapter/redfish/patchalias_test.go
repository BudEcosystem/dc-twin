package redfish

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// A GET works on its own copy of what was PATCHed, nested objects too: one the BMC's captured tree
// does not have was the model's own map, read and bound into outside its lock while the next PATCH
// wrote it (with -race a data race, and without a "concurrent map" crash).
func TestAGetSharesNoPatchedObjectWithTheModel(t *testing.T) {
	tw := upLab(t, "redfish")
	a := tw.Adapter("redfish").(*Adapter)
	for _, d := range tw.Engine.M.Devices {
		b := a.bmcs[d.Path]
		if b == nil || !d.IsHost() || b.dialect.Spec.Manager == "" {
			continue
		}
		call := func(method, body string) int {
			r := httptest.NewRequest(method, b.dialect.Spec.Manager, strings.NewReader(body))
			r.SetBasicAuth(d.Identity.BMCUser, d.Identity.BMCPassword)
			w := httptest.NewRecorder()
			b.ServeHTTP(w, r)
			return w.Code
		}
		if code := call("PATCH", `{"Oem":{"Twin":{"Settings":{"k":0}}}}`); code >= 300 {
			continue // a factory password to change first
		}
		var wg sync.WaitGroup
		wg.Go(func() {
			for i := range 300 {
				call("PATCH", fmt.Sprintf(`{"Oem":{"Twin":{"Settings":{"k%d":%d}}}}`, i, i))
			}
		})
		for range 300 {
			if code := call("GET", ""); code != http.StatusOK {
				t.Errorf("GET: %d", code)
			}
		}
		wg.Wait()
		return
	}
	t.Skip("no BMC to PATCH")
}
