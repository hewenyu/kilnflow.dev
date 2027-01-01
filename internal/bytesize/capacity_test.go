package bytesize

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
