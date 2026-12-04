package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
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
	return runtime.MacStatus{Procs: []runtime.MacProc{}, Toolkit: []toolkit.Item{}}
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
	flag.Parse()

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

	rt := runtime.NewHandlerWith(cfg.Runtime, cfg.CacheDir, cfg.AllowVirtual)
	rt.CleanupOrphans()
	// macos 模式：启动时在后台检测一次预装 AI 工具包，之后心跳每小时触发一次重新检测；都不阻塞心跳。
	if r, ok := rt.(runtime.ToolkitRefresher); ok {
		r.RefreshToolkit()
	}
	handler := &agentHandler{rt: rt}
	client := hub.New(cfg, handler)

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
