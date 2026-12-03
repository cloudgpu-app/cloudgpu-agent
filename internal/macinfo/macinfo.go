// Package macinfo 读一台 Mac 的整机信息，上架和注册时报给 hub。
//
// 只读 sysctl / sw_vers，不需要 root，也不读序列号之类能定位到人的信息。
package macinfo

import (
	"os/exec"
	"strconv"
	"strings"
)

// Info 是货架上展示的硬件事实（型号、芯片、内存、核数、系统版本），外加是否虚拟机。
type Info struct {
	Model     string `json:"model"`      // hw.model，例如 Mac16,10；虚拟机是 VirtualMac2,1
	Chip      string `json:"chip"`       // machdep.cpu.brand_string，例如 Apple M4
	MemoryGB  int    `json:"memory_gb"`  // hw.memsize 换算
	CPUCores  int    `json:"cpu_cores"`  // hw.ncpu
	OSVersion string `json:"os_version"` // sw_vers -productVersion
	Virtual   bool   `json:"virtual"`    // 运行在虚拟机里
}

// runner 方便测试替换。
var runner = func(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).Output()
	return strings.TrimSpace(string(out)), err
}

func sysctl(key string) string {
	v, _ := runner("/usr/sbin/sysctl", "-n", key)
	return v
}

// Scan 读本机信息。读不到的字段留空或 0，不猜。
func Scan() Info {
	info := Info{
		Model: sysctl("hw.model"),
		Chip:  sysctl("machdep.cpu.brand_string"),
	}
	if b, err := strconv.ParseInt(sysctl("hw.memsize"), 10, 64); err == nil && b > 0 {
		info.MemoryGB = int((b + (1<<30)/2) >> 30)
	}
	if n, err := strconv.Atoi(sysctl("hw.ncpu")); err == nil {
		info.CPUCores = n
	}
	info.OSVersion, _ = runner("/usr/bin/sw_vers", "-productVersion")
	info.Virtual = IsVirtual(info.Model, sysctl("kern.hv_vmm_present"), info.Chip)
	return info
}

// IsVirtual 任何一条迹象成立就当虚拟机：型号 VirtualMac、内核报告运行在 hypervisor 下、芯片名带 (Virtual)。
// 个人商家必须整机出租，虚拟机不许上架；判断宁严勿宽。
func IsVirtual(model, hvVmmPresent, chip string) bool {
	return strings.HasPrefix(model, "VirtualMac") ||
		strings.TrimSpace(hvVmmPresent) == "1" ||
		strings.Contains(strings.ToLower(chip), "virtual")
}
