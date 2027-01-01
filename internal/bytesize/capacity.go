package bytesize

const (
	nominalSimReserveMax = 512 << 20
	nominalSimReserveDiv = 16
)

// NominalEstimatedMachineMemory 返回标称套餐模板扣除典型 OS/固件预留后的保守物理内存估算。
func NominalEstimatedMachineMemory(nominalMem int64) int64 {
	if nominalMem <= 0 {
		return 0
	}
	deduct := min(int64(nominalSimReserveMax), nominalMem/nominalSimReserveDiv)
	return max(nominalMem-deduct, 0)
}
