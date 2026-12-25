package tap

import (
	"strings"
	"testing"
)

// TestHBNAgentServesMetadata: NICo's agent in an emulated BlueField runs its own metadata
// service, as a DPU OS runs it (D87), on the address its configuration names.
func TestHBNAgentServesMetadata(t *testing.T) {
	conf, sv := hbnAgentConfig("https://carbide-api.forge:443", "pw")
	var cmd string
	for _, l := range strings.Split(sv, "\n") {
		if strings.HasPrefix(l, "command=/opt/forge/bin/forge-dpu-agent ") {
			cmd = l
		}
	}
	if !strings.Contains(cmd, " run ") || !strings.HasSuffix(cmd, " --enable-metadata-service") {
		t.Fatalf("the agent's program does not enable its metadata service: %q", cmd)
	}
	if !strings.Contains(conf, "[metadata-service]\naddress = \"0.0.0.0:7777\"\n") {
		t.Fatalf("agent.toml names no metadata-service address on :7777:\n%s", conf)
	}
	if !strings.Contains(conf, `api-server = "https://carbide-api.forge:443"`) || !strings.Contains(sv, `NVUE_PASSWORD="pw"`) {
		t.Fatalf("the API URL or NVUE password is lost:\n%s\n%s", conf, sv)
	}
}
