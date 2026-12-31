package store

import "testing"

func TestNominalEstimatedMachineMemory(t *testing.T) {
	t.Parallel()
	const (
		mib = int64(1 << 20)
		gib = int64(1 << 30)
	)
	cases := []struct {
		name string
		in   int64
		want int64
	}{
		{"zero", 0, 0},
		{"negative", -gib, 0},
		{"4GiB扣除256MiB", 4 * gib, 4*gib - 256*mib},
		{"8GiB扣除512MiB", 8 * gib, 8*gib - 512*mib},
		{"16GiB扣除上限512MiB", 16 * gib, 16*gib - 512*mib},
		{"32GiB扣除上限512MiB", 32 * gib, 32*gib - 512*mib},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := NominalEstimatedMachineMemory(tc.in); got != tc.want {
				t.Fatalf("NominalEstimatedMachineMemory(%d) = %d，期望 %d", tc.in, got, tc.want)
			}
		})
	}
}

func TestRunnerCapacityNominalValidAndMatchCapacity(t *testing.T) {
	t.Parallel()
	const (
		mib = int64(1 << 20)
		gib = int64(1 << 30)
	)
	t.Run("2C4G_4C8G_8C16G典型实测通过护栏并按标称匹配", func(t *testing.T) {
		t.Parallel()
		tiers := []struct {
			name    string
			cpu     float64
			nomMem  int64
			realMem int64
		}{
			{"2C4G", 2, 4 * gib, 3*gib + 800*mib},
			{"4C8G_7.8GiB", 4, 8 * gib, 78 * gib / 10},
			{"8C16G_LinuxAMD64", 8, 16 * gib, 16773828608},
			{"8C16G_LinuxARM64", 8, 16 * gib, 16748474368},
			{"8C16G_WindowsAMD64", 8, 16 * gib, 17176121344},
		}
		for _, tc := range tiers {
			rc := &RunnerCapacity{
				Machine: Resources{CPU: tc.cpu, Memory: tc.realMem},
				Limits:  map[string]Resources{"oci": {CPU: tc.cpu, Memory: tc.realMem}},
				MaxJobs: 1,
				Nominal: &Resources{CPU: tc.cpu, Memory: tc.nomMem},
			}
			if !rc.NominalValid() {
				t.Fatalf("%s 应满足 NominalValid", tc.name)
			}
			got, usingNom := rc.MatchCapacity("oci", true, false)
			if !usingNom || got != (Resources{CPU: tc.cpu, Memory: tc.nomMem}) {
				t.Fatalf("%s 非严格 oci MatchCapacity = (%v, %v)，期望 (%v, true)", tc.name, got, usingNom, Resources{CPU: tc.cpu, Memory: tc.nomMem})
			}
			if !got.Covers(Resources{CPU: tc.cpu, Memory: tc.nomMem}) {
				t.Fatalf("%s 应覆盖标称套餐请求", tc.name)
			}
			if got.Covers(Resources{CPU: tc.cpu, Memory: tc.nomMem + gib}) {
				t.Fatalf("%s 不应覆盖超出标称内存的请求", tc.name)
			}
			strictCap, strictNom := rc.MatchCapacity("oci", true, true)
			if strictNom || strictCap.Memory != tc.realMem {
				t.Fatalf("%s strict=true 应回落实测容量，实际 (%v, %v)", tc.name, strictCap, strictNom)
			}
		}
	})

	t.Run("错配小机冒充大档被0.75护栏拦截", func(t *testing.T) {
		t.Parallel()
		smallMem := &RunnerCapacity{
			Machine: Resources{CPU: 4, Memory: 5 * gib},
			MaxJobs: 1,
			Nominal: &Resources{CPU: 4, Memory: 8 * gib},
		}
		if smallMem.NominalValid() {
			t.Fatal("5GiB 实测冒充 8GiB 标称应拒绝")
		}
		if got, usingNom := smallMem.MatchCapacity("oci", true, false); usingNom || got.Memory != 5*gib {
			t.Fatalf("应回落实测 5GiB，实际 (%v, %v)", got, usingNom)
		}
		smallCPU := &RunnerCapacity{
			Machine: Resources{CPU: 2, Memory: 8 * gib},
			MaxJobs: 1,
			Nominal: &Resources{CPU: 4, Memory: 8 * gib},
		}
		if smallCPU.NominalValid() {
			t.Fatal("2C 实测冒充 4C 标称应拒绝")
		}
	})

	t.Run("常驻机永不走标称匹配且弹性机不依赖MaxJobs开关", func(t *testing.T) {
		t.Parallel()
		c := &RunnerCapacity{
			Machine: Resources{CPU: 4, Memory: 78 * gib / 10},
			MaxJobs: 1,
			Nominal: &Resources{CPU: 4, Memory: 8 * gib},
		}
		if got, usingNom := c.MatchCapacity("oci", false, false); usingNom || got.Memory != c.Machine.Memory {
			t.Fatalf("常驻机不应走标称，实际 (%v, %v)", got, usingNom)
		}
		c.MaxJobs = 2
		if !c.NominalValid() {
			t.Fatal("单机单任务下 NominalValid 不应依赖 MaxJobs == 1")
		}
		if got, usingNom := c.MatchCapacity("oci", true, false); !usingNom || got != (Resources{CPU: 4, Memory: 8 * gib}) {
			t.Fatalf("弹性机上报旧版 max_jobs > 1 时也应走标称匹配，实际 (%v, %v)", got, usingNom)
		}
	})

	t.Run("显式缩容的cgroup或Docker上限必须受尊重", func(t *testing.T) {
		t.Parallel()
		c := &RunnerCapacity{
			Machine: Resources{CPU: 4, Memory: 78 * gib / 10},
			Limits: map[string]Resources{
				"host": {CPU: 2, Memory: 4 * gib},
				"oci":  {CPU: 4, Memory: 78 * gib / 10},
			},
			MaxJobs: 1,
			Nominal: &Resources{CPU: 4, Memory: 8 * gib},
		}
		hostCap, hostNom := c.MatchCapacity("host", true, false)
		if !hostNom || hostCap != (Resources{CPU: 2, Memory: 4 * gib}) {
			t.Fatalf("显式 cgroup 缩容应生效，实际 (%v, %v)", hostCap, hostNom)
		}
		ociCap, ociNom := c.MatchCapacity("oci", true, false)
		if !ociNom || ociCap != (Resources{CPU: 4, Memory: 8 * gib}) {
			t.Fatalf("Docker 上限等于宿主内存时应沿用标称 8GiB，实际 (%v, %v)", ociCap, ociNom)
		}
	})
}
