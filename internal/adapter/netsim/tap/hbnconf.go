package tap

import "fmt"

// The instance metadata service an emulated BlueField serves its host (D87): NICo's own agent's,
// run with --enable-metadata-service as a DPU OS runs it, listening where its configuration says
// ([metadata-service] address, NICo's default), and reached from each tenant VRF at
// MetadataAddr:80, which the substrate puts in every VPC's VRF and translates to the agent's port.
const (
	MetadataAddr      = "169.254.169.254"
	metadataPort      = 80
	metadataAgentPort = 7777
)

// hbnAgentConfig is NICo's agent's configuration (/etc/forge/agent.toml) and the supervisord
// programs that run the agent and NICo's DHCP server in an emulated BlueField (D71).
func hbnAgentConfig(apiURL, nvuePassword string) (conf, sv string) {
	conf = fmt.Sprintf(`[forge-system]
api-server = "%s"
root-ca = "/opt/forge/forge_root.pem"

[metadata-service]
address = "0.0.0.0:%d"

[period]
main-loop-active-secs = 5
main-loop-idle-secs = 30
network-config-fetch-secs = 30
version-check-secs = 1800
`, apiURL, metadataAgentPort)
	sv = fmt.Sprintf(`[program:forge-dhcp-server]
command=/opt/forge/bin/forge-dhcp-server --mode dpu --grpc-listen-addr 127.0.0.1:50051
autorestart=true
redirect_stderr=true
stdout_logfile=/var/log/forge-dhcp-server.log

[program:forge-dpu-agent]
command=/opt/forge/bin/forge-dpu-agent --config-path /etc/forge/agent.toml run --dhcp-grpc-server http://127.0.0.1:50051 --skip-upgrade-check --enable-metadata-service
environment=AGENT_PLATFORM_TYPE="containerized",HBN_CONFIG_MODE="nvue-rest",NVUE_HTTPS_ADDRESS="127.0.0.1:8765",NVUE_USERNAME="cumulus",NVUE_PASSWORD="%s",RUST_LOG="info"
autorestart=true
redirect_stderr=true
stdout_logfile=/var/log/forge-dpu-agent.log
`, nvuePassword)
	return conf, sv
}
