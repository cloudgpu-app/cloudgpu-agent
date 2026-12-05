package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	goruntime "runtime"
	"syscall"
	"time"

	"github.com/cloudgpu-app/cloudgpu-agent/internal/config"
	"github.com/cloudgpu-app/cloudgpu-agent/internal/hub"
	"github.com/cloudgpu-app/cloudgpu-agent/internal/runtime"
	"github.com/cloudgpu-app/cloudgpu-agent/internal/toolkit"
)

// agentHandler is the glue between the hub client and the runtime handler.
// Inbound hub messages (reserve / docker_run / release) call these methods
// which in turn delegate to the Docker or Mock runtime.
type agentHandler struct {
	rt runtime.Handler
}

func (a *agentHandler) OnReserve(reqID string, gpuIndex int) (string, error) {
	return a.rt.Reserve(gpuIndex)
}

func (a *agentHandler) OnDockerRun(reqID string, spec runtime.RunSpec) (string, error) {
	return a.rt.Run(spec)
}

// SSHURL 透传给 hub：只有 macos 运行时能交付 SSH 地址。
func (a *agentHandler) SSHURL(claimID string) string {
	if s, ok := a.rt.(runtime.SSHURLer); ok {
		return s.SSHURL(claimID)
	}
	return ""
}

// MacStatus 透传给心跳：只有 macos 运行时有整机状态。
func (a *agentHandler) MacStatus() runtime.MacStatus {
	if r, ok := a.rt.(runtime.MacStatusReporter); ok {
		return r.MacStatus()
	}
	return runtime.MacStatus{Procs: []runtime.MacProc{}, Toolkit: []toolkit.Item{},
		ToolkitStatus: toolkit.StatusChecking, ToolkitMissing: []string{}}
}

func (a *agentHandler) OnRelease(claimID string) error {
	return a.rt.Release(claimID)
}

func (a *agentHandler) OnPrefetch(images []string, frpcURLs []string, frpcSHA256 string) {
	a.rt.Prefetch(images, frpcURLs, frpcSHA256)
}

func main() {
	cfgPath := flag.String("config", "/etc/cloudgpu-agent/config.yaml", "path to config.yaml")
	runtimeOverride := flag.String("runtime", "", "override config runtime: docker, macos or mock")
	record := flag.Bool("toolkit-record", false, "macOS: record the AI toolkit integrity baseline (run as root, no lease)")
	verify := flag.Bool("toolkit-verify", false, "macOS: check the AI toolkit against the baseline and print every finding")
	force := flag.Bool("force", false, "with -toolkit-record: record even while a lease state file exists")
	flag.Parse()

	// 工具包的两个子命令：由 scripts/macos-ai-toolkit.sh 或商家用 sudo 调，跑完就退出，不连 hub。
	if *record {
		os.Exit(toolkitRecord(*force))
	}
	if *verify {
		os.Exit(toolkitVerify())
	}

	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	log.Printf("cloudgpu-agent %s starting, config=%s", hub.AgentVersion, *cfgPath)

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("config load failed: %v", err)
	}
	// agent_id 为空时只生成一次并写回配置文件。以前 Save() 从没被调用过，
	// 每次重启都换一个新 id：hub 侧多一行 p2p_agent，lease 表还指着旧的死 id。
	// 写回失败只告警不退出 —— 本次进程内的 id 仍然一致，下次重启再试。
	// 必须在应用 --runtime 覆盖之前写，否则命令行临时指定的 mock 会被固化进文件。
	if cfg.AgentID == "" {
		host, _ := os.Hostname()
		cfg.AgentID = fmt.Sprintf("agent-%s-%d", host, time.Now().UnixNano())
		if err := config.Save(*cfgPath, cfg); err != nil {
			log.Printf("WARN: could not persist generated agent_id to %s: %v (id will change on next restart)", *cfgPath, err)
		} else {
			log.Printf("generated agent_id=%s and saved to %s", cfg.AgentID, *cfgPath)
		}
	}
	if *runtimeOverride != "" {
		cfg.Runtime = *runtimeOverride
	}
	log.Printf("runtime=%s hub=%s heartbeat=%ds cache=%s(%dGB)",
		cfg.Runtime, cfg.HubURL, cfg.HeartbeatSeconds, cfg.CacheDir, cfg.CacheMaxGB)

	macOpts := runtime.MacOptions{AllowVirtual: cfg.AllowVirtual, TenantAdmin: cfg.TenantAdmin()}
	if cfg.Runtime == "macos" {
		// agent 自己的二进制、配置、LaunchDaemon：启动时拍快照，退租后比对（管理员租户能改它们）。
		macOpts.SelfFiles = []string{*cfgPath, launchDaemonPlist}
		if exe, err := os.Executable(); err == nil {
			if real, err := filepath.EvalSymlinks(exe); err == nil {
				exe = real
			}
			macOpts.SelfFiles = append(macOpts.SelfFiles, exe)
		}
		log.Printf("macos: whole-Mac tenants are admins=%v (config mac_tenant_admin)", macOpts.TenantAdmin)
	}
	rt := runtime.NewHandlerOpts(cfg.Runtime, cfg.CacheDir, macOpts)
	rt.CleanupOrphans()
	// macos 模式：启动时在后台全面检查一次预装 AI 工具包，之后心跳每小时、退租后马上再查；都不阻塞心跳。
	if r, ok := rt.(runtime.ToolkitRefresher); ok {
		r.RefreshToolkit()
	}
	handler := &agentHandler{rt: rt}
	client := hub.New(cfg, handler)
	// 收到设备凭据时原子写回同一个配置文件
	client.ConfigPath = *cfgPath

	ctx, cancel := context.WithCancel(context.Background())
	sigc := make(chan os.Signal, 1)
	signal.Notify(sigc, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		s := <-sigc
		log.Printf("signal %s — shutting down", s)
		cancel()
	}()

	if err := client.Run(ctx); err != nil {
		log.Printf("hub client exited: %v", err)
	}
	log.Printf("bye")
}

// launchDaemonPlist 是 install-macos.sh 写的 LaunchDaemon。
const launchDaemonPlist = "/Library/LaunchDaemons/app.cloudgpu.agent.plist"

// toolkitRecord：记录预装 AI 工具包的完整性基线和开机自启 / 全局配置基线。
// 只在商家确认这台机器干净时运行（装完工具包、或看过检查结果并处理完之后）。
func toolkitRecord(force bool) int {
	if goruntime.GOOS != "darwin" {
		fmt.Fprintln(os.Stderr, "错误：-toolkit-record 只用于 macOS 整机出租。")
		return 2
	}
	if os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "错误：需要 root：sudo "+os.Args[0]+" -toolkit-record")
		return 2
	}
	if _, err := os.Stat(runtime.MacClaimFile); !errors.Is(err, fs.ErrNotExist) && !force {
		fmt.Fprintln(os.Stderr, "错误：这台 Mac 上有租约在进行，或上一个租户还没清理（"+runtime.MacClaimFile+
			" 存在）。租户在的时候记录，等于把租户的改动当成正常。请等租约结束后再运行；确实要记录请加 -force。")
		return 1
	}
	s := toolkit.New()
	rec, problems := s.MakeRecord(time.Now())
	for _, t := range rec.Tools {
		fmt.Printf("  [记录] %s\n", t.Name)
	}
	for _, p := range problems {
		fmt.Printf("  [没记上] %s\n", p)
	}
	fmt.Printf("  开机自启 / 全局配置：%d 个文件\n", len(rec.Persistence.Files))
	if err := s.SaveRecord(rec); err != nil {
		fmt.Fprintf(os.Stderr, "错误：写 %s 失败：%v\n", toolkit.IntegrityPath, err)
		return 1
	}
	fmt.Printf("  [ok] 基线已写入 %s；agent 会在下一次心跳时发现并重新检查。\n", toolkit.IntegrityPath)
	return 0
}

// toolkitVerify：按磁盘上的基线全面检查一次，把每一条发现（带真实路径）打印给商家看。全部通过返回 0。
func toolkitVerify() int {
	if goruntime.GOOS != "darwin" {
		fmt.Fprintln(os.Stderr, "错误：-toolkit-verify 只用于 macOS 整机出租。")
		return 2
	}
	if os.Geteuid() != 0 {
		fmt.Fprintln(os.Stderr, "错误：需要 root：sudo "+os.Args[0]+" -toolkit-verify")
		return 2
	}
	if _, err := os.Stat(runtime.MacClaimFile); err == nil {
		fmt.Println("  注意：有租约在进行，租户账号会被报成新账号，租户的改动也会被报出来。")
	}
	s := toolkit.New()
	res := s.Check(toolkit.CheckInput{Record: s.ReadRecordBytes()})
	for _, it := range res.Items {
		fmt.Printf("  [ok]   %-15s %s\n", it.Name, it.Version)
	}
	for _, d := range res.Details {
		fmt.Printf("  [!]    %s\n", d)
	}
	fmt.Printf("  toolkitStatus=%s toolkitMissing=%v\n", res.Status, res.Missing)
	if res.Status != toolkit.StatusOK {
		return 1
	}
	return 0
}
