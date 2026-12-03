package macinfo

import "testing"

func TestIsVirtual(t *testing.T) {
	cases := []struct {
		model, hv, chip string
		want            bool
	}{
		{"Mac16,10", "0", "Apple M4", false},
		{"Mac16,10", "", "Apple M4", false},
		{"VirtualMac2,1", "1", "Apple M5 Pro (Virtual)", true}, // NoMac 实测值
		{"Mac16,10", "1", "Apple M4", true},
		{"Mac16,10", "0", "Apple M4 (Virtual)", true},
	}
	for _, c := range cases {
		if got := IsVirtual(c.model, c.hv, c.chip); got != c.want {
			t.Errorf("IsVirtual(%q,%q,%q)=%v want %v", c.model, c.hv, c.chip, got, c.want)
		}
	}
}

func TestScanParses(t *testing.T) {
	old := runner
	defer func() { runner = old }()
	vals := map[string]string{
		"hw.model": "VirtualMac2,1", "machdep.cpu.brand_string": "Apple M5 Pro (Virtual)",
		"hw.memsize": "8589934592", "hw.ncpu": "6", "kern.hv_vmm_present": "1",
	}
	runner = func(name string, args ...string) (string, error) {
		if name == "/usr/bin/sw_vers" {
			return "26.6.2", nil
		}
		return vals[args[len(args)-1]], nil
	}
	got := Scan()
	want := Info{Model: "VirtualMac2,1", Chip: "Apple M5 Pro (Virtual)", MemoryGB: 8, CPUCores: 6, OSVersion: "26.6.2", Virtual: true}
	if got != want {
		t.Fatalf("Scan()=%+v want %+v", got, want)
	}
}
