package runner

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/runnerkit"
)

// cgroup v2：取进程所在 cgroup 及其上层中最严格的 CPU 配额和内存上限（例如 systemd 的 CPUQuota=200%、MemoryMax=6G）。
func TestCgroupLimits(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	svc := "user.slice/user-1001.slice/user@1001.service/app.slice/kiln-runner.service"
	files := map[string]string{
		"cpu.max":                            "max 100000\n",
		"user.slice/memory.max":              "max\n",
		"user.slice/user-1001.slice/cpu.max": "300000 100000\n",
		svc + "/cpu.max":                     "200000 100000\n",
		svc + "/memory.max":                  "6442450944\n",
		"user.slice/user-1001.slice/user@1001.service/memory.max": "8589934592\n",
	}
	for p, c := range files {
		mustWrite(t, filepath.Join(root, p), c)
	}
	proc := filepath.Join(t.TempDir(), "cgroup")
	mustWrite(t, proc, "0::/"+svc+"\n")
	cpu, mem := cgroupLimits(proc, root)
	if cpu != 2 || mem != 6<<30 {
		t.Errorf("cgroupLimits = %v CPU, %d", cpu, mem)
	}
	// cgroup v1 或没有限制
	mustWrite(t, proc, "12:cpu,cpuacct:/user.slice\n")
	if cpu, mem := cgroupLimits(proc, root); cpu != 0 || mem != 0 {
		t.Errorf("cgroup v1 = %v, %d，应为 0", cpu, mem)
	}
	if cpu, mem := cgroupLimits(filepath.Join(root, "missing"), root); cpu != 0 || mem != 0 {
		t.Errorf("没有 /proc/self/cgroup = %v, %d", cpu, mem)
	}
}

// 上报的容量：机器规格、预留、各 executor 的固定上限（没有限制的不上报）和 max_jobs。
func TestHostCapacity(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("fake docker 脚本需要 /bin/sh")
	}
	dir := t.TempDir()
	docker := filepath.Join(dir, "docker")
	if err := os.WriteFile(docker, []byte("#!/bin/sh\necho 4 8326250496\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	h := hostInfo{totalCPU: 10, totalMem: 16 << 30, limits: detectLimits(t.Context(), docker, testProbeTimeout)}
	h.limits["host"] = &runnerv1.Resources{} // 没有限制
	cfg := &Config{ReserveCPU: 2, ReserveMemory: "4Gi"}
	c := h.capacity(cfg)
	if c.Machine.Cpu != 10 || c.Machine.MemoryBytes != 16<<30 || c.Reserved.Cpu != 2 || c.Reserved.MemoryBytes != 4<<30 || c.MaxJobs != 1 {
		t.Errorf("capacity = %v", c)
	}
	if l := c.ExecutorLimits["oci"]; l.GetCpu() != 4 || l.GetMemoryBytes() != 8326250496 {
		t.Errorf("oci 上限 = %v", l)
	}
	if _, ok := c.ExecutorLimits["host"]; ok {
		t.Error("没有限制的 executor 不应上报")
	}
	// 显式不预留
	cfg = &Config{ReserveMemory: "0"}
	if cfg.reserveMemoryBytes() != 0 {
		t.Error(`reserve_memory = "0" 应表示不预留`)
	}
}

// 显式写 reserve_cpu = 0 表示不预留；没有写时使用默认值。
func TestLoadConfigReserveZero(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	mustWrite(t, filepath.Join(dir, runnerkit.ConfigFileName), "reserve_cpu = 0\nreserve_memory = \"0\"\n")
	cfg, err := LoadConfig(dir)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ReserveCPU != 0 || cfg.reserveMemoryBytes() != 0 {
		t.Errorf("reserve = %v, %d", cfg.ReserveCPU, cfg.reserveMemoryBytes())
	}
	cfg, err = LoadConfig(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ReserveCPU != defaultReserveCPU || cfg.reserveMemoryBytes() != defaultReserveMemoryBytes {
		t.Errorf("默认 reserve = %v, %d", cfg.ReserveCPU, cfg.reserveMemoryBytes())
	}
	if h, l := cfg.diskWatermarks(); h != 80 || l != 65 {
		t.Errorf("默认水位 = %d, %d", h, l)
	}
	mustWrite(t, filepath.Join(dir, runnerkit.ConfigFileName), "toolcache_max_size = \"lots\"\n")
	if _, err := LoadConfig(dir); err == nil {
		t.Error("无效的 toolcache_max_size 应报错")
	}
}

func TestRunnerCapacityOCIResources(t *testing.T) {
	t.Parallel()
	const (
		mib = int64(1 << 20)
		gib = int64(1 << 30)
	)
	cases := []struct {
		name     string
		cap      runnerCapacity
		jobCPU   float64
		jobMem   int64
		services int
		wantCPU  float64
		wantMem  int64
	}{
		{
			name:    "4C8G无预留释放全核并扣1GiB安全垫",
			cap:     runnerCapacity{machine: runnerResources{cpu: 4, memory: 8 * gib}},
			jobCPU:  2,
			jobMem:  4 * gib,
			wantCPU: 4,
			wantMem: 7 * gib,
		},
		{
			name:     "4C8G含1个service再扣512MiB",
			cap:      runnerCapacity{machine: runnerResources{cpu: 4, memory: 8 * gib}},
			jobCPU:   2,
			jobMem:   4 * gib,
			services: 1,
			wantCPU:  4,
			wantMem:  7*gib - 512*mib,
		},
		{
			name:     "多service预留总量不超过可用内存三分之一",
			cap:      runnerCapacity{machine: runnerResources{cpu: 4, memory: 8 * gib}},
			jobCPU:   2,
			jobMem:   4 * gib,
			services: 6,
			wantCPU:  4,
			wantMem:  7*gib - (7*gib)/3,
		},
		{
			name: "reserved大于1GiB时优先使用reserved安全垫",
			cap: runnerCapacity{
				machine:  runnerResources{cpu: 8, memory: 16 * gib},
				reserved: runnerResources{cpu: 1, memory: 2 * gib},
			},
			jobCPU:  2,
			jobMem:  4 * gib,
			wantCPU: 7,
			wantMem: 14 * gib,
		},
		{
			name:    "小内存机器强制保底八分之一安全垫",
			cap:     runnerCapacity{machine: runnerResources{cpu: 2, memory: 4 * gib}},
			jobCPU:  2,
			jobMem:  4 * gib,
			wantCPU: 2,
			wantMem: 4*gib - 512*mib,
		},
		{
			name:     "含service时主容器上限扣留serviceReserve不被jobMem吃掉",
			cap:      runnerCapacity{machine: runnerResources{cpu: 4, memory: 8 * gib}},
			jobCPU:   2,
			jobMem:   6*gib + 800*mib,
			services: 2,
			wantCPU:  4,
			wantMem:  6 * gib,
		},
		{
			name:     "4C8G实测7.8GiB接8GiB套餐单且含1个service保留安全垫与service空间",
			cap:      runnerCapacity{machine: runnerResources{cpu: 4, memory: 78 * gib / 10}},
			jobCPU:   4,
			jobMem:   8 * gib,
			services: 1,
			wantCPU:  4,
			wantMem:  (78 * gib / 10) - (78*gib/10)/8 - 512*mib,
		},
		{
			name: "Docker虚拟机上限低于宿主机时受限于OCI上限",
			cap: runnerCapacity{
				machine:  runnerResources{cpu: 8, memory: 16 * gib},
				reserved: runnerResources{cpu: 1, memory: 0},
				limits:   map[string]runnerResources{"oci": {cpu: 4, memory: 8 * gib}},
			},
			jobCPU:  2,
			jobMem:  4 * gib,
			wantCPU: 4,
			wantMem: 7 * gib,
		},
		{
			name:    "机器内存未知时保留job内存配额",
			cap:     runnerCapacity{machine: runnerResources{cpu: 4, memory: 0}},
			jobCPU:  2,
			jobMem:  4 * gib,
			wantCPU: 4,
			wantMem: 4 * gib,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			plan := c.cap.planOCIResources(c.jobCPU, c.jobMem, c.services)
			if plan.cpu != c.wantCPU || plan.memory != c.wantMem {
				t.Errorf("planOCIResources = (%.2f, %d)，期望 (%.2f, %d)", plan.cpu, plan.memory, c.wantCPU, c.wantMem)
			}
		})
	}
}

func TestRunnerEffectiveOCIResourcesUnified(t *testing.T) {
	t.Parallel()
	const (
		mib = int64(1 << 20)
		gib = int64(1 << 30)
	)
	spec := &runnerv1.JobSpec{
		Resources: &runnerv1.Resources{Cpu: 2, MemoryBytes: 4 * gib},
		Services:  []*runnerv1.Service{{Name: "db", Image: "postgres:16"}},
	}
	cap4C8G := &runnerCapacity{machine: runnerResources{cpu: 4, memory: 8 * gib}}

	t.Run("弹性机统一释放全量配额", func(t *testing.T) {
		t.Parallel()
		r := &Runner{cfg: &Config{}, ephemeral: EphemeralOptions{Enabled: true}, capacityOverride: cap4C8G}
		if got := r.modeLabel(); got != "弹性" {
			t.Errorf("modeLabel = %q，期望 弹性", got)
		}
		cpu, mem := r.effectiveOCIResources(spec)
		if cpu != 4 || mem != 7*gib-512*mib {
			t.Errorf("effectiveOCIResources = (%.2f, %d)，期望 (4.00, %d)", cpu, mem, 7*gib-512*mib)
		}
	})

	t.Run("常驻机统一释放全量配额且遵守预留与services", func(t *testing.T) {
		t.Parallel()
		r := &Runner{
			cfg: &Config{},
			capacityOverride: &runnerCapacity{
				machine:  runnerResources{cpu: 8, memory: 16 * gib},
				reserved: runnerResources{cpu: 2, memory: 4 * gib},
				limits:   map[string]runnerResources{"oci": {cpu: 6, memory: 16 * gib}},
			},
		}
		if got := r.modeLabel(); got != "常驻" {
			t.Errorf("modeLabel = %q，期望 常驻", got)
		}
		cpu, mem := r.effectiveOCIResources(spec)
		if cpu != 6 || mem != 12*gib-512*mib {
			t.Errorf("effectiveOCIResources = (%.2f, %d)，期望 (6.00, %d)", cpu, mem, 12*gib-512*mib)
		}
	})
}

func TestFormatExecutorResourceSummaryThreePaths(t *testing.T) {
	t.Parallel()
	const gib = int64(1 << 30)
	real78 := 78 * gib / 10

	t.Run("Linux OCI 弹性机含 services 与安全垫", func(t *testing.T) {
		t.Parallel()
		rc := runnerCapacity{
			machine: runnerResources{cpu: 4, memory: real78},
			limits:  map[string]runnerResources{"oci": {cpu: 4, memory: real78}},
		}
		plan := rc.planOCIResources(4, 8*gib, 1)
		msg := formatExecutorResourceSummary("oci", "linux/amd64", "弹性", rc, runnerResources{cpu: 4, memory: 8 * gib}, &plan, 4)
		for _, want := range []string{"oci", "弹性", "linux/amd64", "实际可用", "单机单任务释放整机可分配 CPU", "宿主安全垫", "1 个 services 预留", "KILN_CPU_COUNT=4"} {
			if !strings.Contains(msg, want) {
				t.Errorf("Linux OCI 日志缺少 %q：%s", want, msg)
			}
		}
	})

	t.Run("Linux OCI 常驻机含预留与安全垫", func(t *testing.T) {
		t.Parallel()
		rc := runnerCapacity{
			machine:  runnerResources{cpu: 8, memory: 16 * gib},
			reserved: runnerResources{cpu: 2, memory: 4 * gib},
			limits:   map[string]runnerResources{"oci": {cpu: 8, memory: 16 * gib}},
		}
		plan := rc.planOCIResources(1, gib, 0)
		msg := formatExecutorResourceSummary("oci", "linux/amd64", "常驻", rc, runnerResources{cpu: 1, memory: gib}, &plan, 6)
		for _, want := range []string{"oci", "常驻", "linux/amd64", "单机单任务释放整机可分配 CPU", "宿主安全垫", "KILN_CPU_COUNT=6"} {
			if !strings.Contains(msg, want) {
				t.Errorf("Linux OCI 常驻日志缺少 %q：%s", want, msg)
			}
		}
	})

	t.Run("Linux host 含 cgroup 限制", func(t *testing.T) {
		t.Parallel()
		rc := runnerCapacity{
			machine: runnerResources{cpu: 4, memory: real78},
			limits:  map[string]runnerResources{"host": {cpu: 2, memory: 4 * gib}},
		}
		msg := formatExecutorResourceSummary("host", "linux/amd64", "弹性", rc, runnerResources{cpu: 2, memory: 4 * gib}, nil, 2)
		for _, want := range []string{"host", "linux/amd64", "实际可用", "cgroup 限制", "KILN_CPU_COUNT=2", "内存不设容器上限"} {
			if !strings.Contains(msg, want) {
				t.Errorf("Linux host 日志缺少 %q：%s", want, msg)
			}
		}
	})

	t.Run("Windows host", func(t *testing.T) {
		t.Parallel()
		rc := runnerCapacity{
			machine: runnerResources{cpu: 8, memory: 17176121344},
		}
		msg := formatExecutorResourceSummary("host", "windows/amd64", "弹性", rc, runnerResources{cpu: 8, memory: 16 * gib}, nil, 8)
		for _, want := range []string{"host", "windows/amd64", "实际可用", "Windows host", "KILN_CPU_COUNT=8", "内存不设容器上限"} {
			if !strings.Contains(msg, want) {
				t.Errorf("Windows host 日志缺少 %q：%s", want, msg)
			}
		}
	})
}
