package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/netscope/netscope/agent/internal/dhcpserver"
	"github.com/netscope/netscope/agent/internal/discovery"
	"github.com/netscope/netscope/agent/internal/dnsfilter"
	"github.com/netscope/netscope/agent/internal/health"
	"github.com/netscope/netscope/agent/internal/portscan"
	"github.com/netscope/netscope/agent/internal/transport"
)

const AppVersion = "1.0.0"

func main() {
	var (
		cidrFlag        = flag.String("cidr", "", "Target private subnet CIDR (e.g. 192.168.1.0/24). Auto-detected if omitted.")
		serverFlag      = flag.String("server", "http://localhost:8000", "NetScope backend API server URL")
		tokenFlag       = flag.String("token", "", "Agent enrollment token")
		rateLimitMs     = flag.Int("rate-limit", 10, "Delay in milliseconds between packet bursts for polite scanning")
		jsonOutput      = flag.Bool("json", false, "Output results as formatted JSON")
		daemonMode      = flag.Bool("daemon", false, "Run continuously as a background monitoring service")
		pollIntervalSec = flag.Int("interval", 60, "Interval in seconds between scan cycles in daemon mode")
		noPortScan      = flag.Bool("no-portscan", false, "Skip TCP port scanning (fast L2/L3 discovery only)")
		healthOnly      = flag.Bool("health-only", false, "Run latency, jitter and DNS health checks only and exit")
		dnsGuard        = flag.Bool("dns-guard", false, "Run local DNS filtering proxy & social media sinkhole")
		enableDHCP      = flag.Bool("dhcp", false, "Run NetScope DHCP server (optional, when router DHCP is disabled)")
		dnsListen       = flag.String("dns-listen", ":53", "DNS listener address (e.g. :53 or :5353)")
		dnsUpstream     = flag.String("dns-upstream", "1.1.1.1:53", "Upstream DNS resolver for allowed queries")
		blockSocial     = flag.Bool("block-social", true, "Sinkhole social media domain lookups (TikTok, Meta, X, etc.)")
		versionFlag     = flag.Bool("version", false, "Print NetScope agent version and exit")
	)
	flag.Parse()

	if *versionFlag {
		fmt.Printf("OTNET Agent v%s (Enterprise Network Security & Guard Platform)\n", AppVersion)
		return
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Handle graceful shutdown
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigChan
		fmt.Fprintln(os.Stderr, "\nReceived shutdown signal. Stopping NetScope Agent...")
		cancel()
	}()

	// 1. Health-Only Mode
	if *healthOnly {
		fmt.Println("Running NetScope network health diagnostics...")
		metrics := health.CheckNetworkHealth(ctx, "")
		data, _ := json.MarshalIndent(metrics, "", "  ")
		fmt.Println(string(data))
		return
	}

	// 2. DNS Guard / Content Filter Mode
	if *dnsGuard {
		fmt.Println("=======================================================")
		fmt.Printf(" OTNET Guard: DNS Filter & Content Security\n")
		fmt.Printf(" Listening on: %s | Upstream: %s | Backend: %s\n", *dnsListen, *dnsUpstream, *serverFlag)
		fmt.Println("=======================================================")

		engine := dnsfilter.NewFilterEngine(*blockSocial)
		dnsSrv := dnsfilter.NewDNSServer(*dnsListen, *dnsUpstream, engine)

		serverURL := *serverFlag
		if serverURL == "" {
			serverURL = "http://localhost:8000"
		}

		// Start NetScope DHCP Server if enabled (forces all LAN devices to use NetScope DNS without touching phones)
		if *enableDHCP {
			dhcpCfg := dhcpserver.Config{
				ServerIP:   net.ParseIP("192.168.0.102"),
				GatewayIP:  net.ParseIP("192.168.0.1"),
				DNSIP:      net.ParseIP("192.168.0.102"),
				SubnetMask: net.CIDRMask(24, 32),
				StartIP:    net.ParseIP("192.168.0.105"),
				EndIP:      net.ParseIP("192.168.0.200"),
				LeaseTime:  2 * time.Hour,
			}
			dhcpSrv := dhcpserver.New(dhcpCfg, func(lease dhcpserver.Lease) {
				fmt.Printf("[DHCP LEASE] Device connected: %s (%s) -> IP %s\n", lease.MAC, lease.Hostname, lease.IP)
			})
			go func() {
				if err := dhcpSrv.Start(ctx); err != nil {
					fmt.Printf("[DHCP Warning] DHCP server could not bind (port 67 in use or permission denied): %v\n", err)
				}
			}()
		}

		// Dynamically sync filter policies from backend every 5 seconds
		go func() {
			client := &http.Client{Timeout: 3 * time.Second}
			ticker := time.NewTicker(5 * time.Second)
			defer ticker.Stop()

			type PolicyResp struct {
				BlockSocialMedia bool     `json:"block_social_media"`
				BlockStreaming   bool     `json:"block_streaming"`
				BlockGaming      bool     `json:"block_gaming"`
				CustomBlacklist  []string `json:"custom_blacklist"`
				CustomWhitelist  []string `json:"custom_whitelist"`
				AllowedSocialIPs []string `json:"allowed_social_ips"`
				GroundedIPs      []string `json:"grounded_ips"`
			}

			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					resp, err := client.Get(fmt.Sprintf("%s/api/v1/filtering/policies", serverURL))
					if err == nil && resp.StatusCode == 200 {
						var pol PolicyResp
						if decErr := json.NewDecoder(resp.Body).Decode(&pol); decErr == nil {
							engine.SetBlockSocialMedia(pol.BlockSocialMedia)
							engine.SetBlockStreaming(pol.BlockStreaming)
							engine.SetCustomBlacklist(pol.CustomBlacklist)
							engine.SetCustomWhitelist(pol.CustomWhitelist)
							engine.SetAllowedSocialIPs(pol.AllowedSocialIPs)
							engine.SetGroundedIPs(pol.GroundedIPs)
						}
						resp.Body.Close()
					}
				}
			}
		}()

		dnsSrv.SetLogCallback(func(log dnsfilter.QueryLog) {
			statusTag := "[ALLOWED]"
			if log.IsBlocked {
				statusTag = "[BLOCKED - SINKHOLE 0.0.0.0]"
			}
			fmt.Printf("[%s] %-15s -> %-30s (%s) %s\n",
				log.Timestamp.Format("15:04:05"), log.ClientIP, log.Domain, log.ServiceName, statusTag)

			// Forward to central NetScope API
			go func(l dnsfilter.QueryLog) {
				payload, err := json.Marshal(map[string]interface{}{
					"client_ip":    l.ClientIP,
					"domain":       l.Domain,
					"category":     string(l.Category),
					"service_name": l.ServiceName,
					"is_blocked":   l.IsBlocked,
					"query_type":   l.QueryType,
				})
				if err == nil {
					endpoint := fmt.Sprintf("%s/api/v1/filtering/logs", serverURL)
					resp, postErr := http.Post(endpoint, "application/json", bytes.NewReader(payload))
					if postErr == nil {
						resp.Body.Close()
					}
				}
			}(log)
		})

		if err := dnsSrv.Start(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "DNS Guard error: %v\n", err)
		}
		return
	}

	// 2. Configure Discovery Engine
	opts := discovery.DefaultEngineOptions()
	opts.TargetCIDR = *cidrFlag
	opts.ScanPorts = !*noPortScan
	opts.RateLimitDelay = time.Duration(*rateLimitMs) * time.Millisecond
	opts.PortsToScan = portscan.CommonPorts

	hostname, _ := os.Hostname()
	opts.AgentUUID = fmt.Sprintf("agent-%s", hostname)

	engine := discovery.NewDiscoveryEngine(opts)

	// Configure Transport Client
	transClient := transport.NewTransportClient(transport.ClientOptions{
		ServerURL:       *serverFlag,
		EnrollmentToken: *tokenFlag,
		AgentUUID:       opts.AgentUUID,
		Hostname:        hostname,
		ClientTimeout:   10 * time.Second,
	})

	if *tokenFlag != "" {
		fmt.Printf("Enrolling NetScope Agent with %s...\n", *serverFlag)
		if err := transClient.Enroll(ctx); err != nil {
			fmt.Fprintf(os.Stderr, "Enrollment failed: %v (continuing offline)\n", err)
		} else {
			fmt.Println("Agent enrollment successful.")
		}
	}

	runCycle := func() {
		fmt.Fprintf(os.Stderr, "[%s] Starting NetScope network scan cycle...\n", time.Now().Format("15:04:05"))
		report, err := engine.Run(ctx)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error during network scan: %v\n", err)
			return
		}

		if *jsonOutput {
			data, _ := json.MarshalIndent(report, "", "  ")
			fmt.Println(string(data))
		} else {
			fmt.Printf("\n=== NetScope Discovery Report (%s) ===\n", report.Subnet)
			fmt.Printf("Scan Duration: %d ms | Total Scanned: %d | Alive Hosts Found: %d\n",
				report.DurationMs, report.TotalHosts, report.ActiveHosts)
			fmt.Printf("Network Security Score: %d / 100\n", report.SecurityScore)
			fmt.Printf("Gateway Latency: %.2f ms | Internet Latency: %.2f ms | Jitter: %.2f ms | Packet Loss: %.1f%%\n\n",
				report.HealthMetrics.GatewayLatency, report.HealthMetrics.InternetLatency,
				report.HealthMetrics.JitterMs, report.HealthMetrics.PacketLossPct)

			fmt.Println("DISCOVERED HOSTS:")
			for i, dev := range report.Devices {
				fmt.Printf("[%2d] %-15s | %-17s | %-10s | %-20s | %s\n",
					i+1, dev.IPAddress, dev.MACAddress, dev.DeviceType, dev.Vendor, dev.Hostname)
				for _, p := range dev.OpenPorts {
					riskTag := ""
					if p.IsRisky {
						riskTag = " [RISKY]"
					}
					fmt.Printf("     -> Port %d/%s (%s)%s\n", p.Port, p.Protocol, p.ServiceName, riskTag)
				}
			}

			if len(report.Findings) > 0 {
				fmt.Println("\nSECURITY FINDINGS:")
				for _, f := range report.Findings {
					fmt.Printf(" [!] [%s] %s (%s) - %s\n", f.Severity, f.Title, f.TargetIP, f.Remediation)
				}
			}
			fmt.Println()
		}

		// Transmit or Queue Report
		if *serverFlag != "" {
			err := transClient.QueueOrSend(ctx, report)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Telemetry transmission note: %v\n", err)
			} else {
				fmt.Fprintf(os.Stderr, "Telemetry successfully uploaded to %s\n", *serverFlag)
			}
		}
	}

	// Single run or daemon loop
	if !*daemonMode {
		runCycle()
		return
	}

	fmt.Printf("NetScope Agent running in daemon mode (polling every %ds)...\n", *pollIntervalSec)
	ticker := time.NewTicker(time.Duration(*pollIntervalSec) * time.Second)
	defer ticker.Stop()

	runCycle()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runCycle()
		}
	}
}

