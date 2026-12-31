//go:build windows

package main

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"time"
	"unsafe"
)

// Ресурсы компьютера на Windows: функции kernel32 (без внешних зависимостей).
// Разбивки по комнатам нет: без виртуальных экранов процессы Chromium комнаты не отличить надёжно.

var (
	kernel32                 = syscall.NewLazyDLL("kernel32.dll")
	procGetSystemTimes       = kernel32.NewProc("GetSystemTimes")
	procGlobalMemoryStatusEx = kernel32.NewProc("GlobalMemoryStatusEx")
	procGetDiskFreeSpaceExW  = kernel32.NewProc("GetDiskFreeSpaceExW")
	procGetProcessMemoryInfo = kernel32.NewProc("K32GetProcessMemoryInfo")
)

type memoryStatusEx struct {
	Length               uint32
	MemoryLoad           uint32
	TotalPhys            uint64
	AvailPhys            uint64
	TotalPageFile        uint64
	AvailPageFile        uint64
	TotalVirtual         uint64
	AvailVirtual         uint64
	AvailExtendedVirtual uint64
}

type processMemoryCounters struct {
	Cb                         uint32
	PageFaultCount             uint32
	PeakWorkingSetSize         uintptr
	WorkingSetSize             uintptr
	QuotaPeakPagedPoolUsage    uintptr
	QuotaPagedPoolUsage        uintptr
	QuotaPeakNonPagedPoolUsage uintptr
	QuotaNonPagedPoolUsage     uintptr
	PagefileUsage              uintptr
	PeakPagefileUsage          uintptr
}

const processQueryLimitedInformation = 0x1000

func ft64(f syscall.Filetime) uint64 { return uint64(f.HighDateTime)<<32 | uint64(f.LowDateTime) }

func (m *sysMonitor) sample() {
	now := time.Now()
	st := sysStats{At: now, Cores: runtime.NumCPU()}

	var idle, kernel, user syscall.Filetime
	if r, _, _ := procGetSystemTimes.Call(uintptr(unsafe.Pointer(&idle)), uintptr(unsafe.Pointer(&kernel)), uintptr(unsafe.Pointer(&user))); r != 0 {
		total, idl := ft64(kernel)+ft64(user), ft64(idle) // время ядра включает простой
		if m.prevCPU[0] > 0 && total > m.prevCPU[0] {
			st.CPU = 100 * (1 - float64(idl-m.prevCPU[1])/float64(total-m.prevCPU[0]))
		}
		m.prevCPU = [2]uint64{total, idl}
	}
	ms := memoryStatusEx{Length: uint32(unsafe.Sizeof(memoryStatusEx{}))}
	if r, _, _ := procGlobalMemoryStatusEx.Call(uintptr(unsafe.Pointer(&ms))); r != 0 {
		st.MemTotal = int(ms.TotalPhys >> 20)
		st.MemUsed = int((ms.TotalPhys - ms.AvailPhys) >> 20)
		// Выделенная память (commit) и её предел (ОЗУ + файл подкачки). Когда выделено упирается в предел,
		// Windows отказывает в памяти и вкладки Chromium падают — это важнее «занятой» физической памяти.
		st.CommitTotal = int(ms.TotalPageFile >> 20)
		st.CommitUsed = int((ms.TotalPageFile - ms.AvailPageFile) >> 20)
	}
	dir, _ := os.Getwd()
	root := filepath.VolumeName(dir) + `\`
	if p, err := syscall.UTF16PtrFromString(root); err == nil {
		var free, total, totalFree uint64
		if r, _, _ := procGetDiskFreeSpaceExW.Call(uintptr(unsafe.Pointer(p)), uintptr(unsafe.Pointer(&free)), uintptr(unsafe.Pointer(&total)), uintptr(unsafe.Pointer(&totalFree))); r != 0 {
			st.DiskTotal = int(total >> 20)
			st.DiskUsed = int((total - totalFree) >> 20)
		}
	}

	// Процессы
	dt := now.Sub(m.prevAt).Seconds()
	cur := map[int]uint64{}
	var procs []procInfo
	if snap, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0); err == nil {
		var pe syscall.ProcessEntry32
		pe.Size = uint32(unsafe.Sizeof(pe))
		for err := syscall.Process32First(snap, &pe); err == nil; err = syscall.Process32Next(snap, &pe) {
			pid := int(pe.ProcessID)
			if pid == 0 {
				continue
			}
			p := procInfo{PID: pid, Name: syscall.UTF16ToString(pe.ExeFile[:])}
			if h, err := syscall.OpenProcess(processQueryLimitedInformation, false, pe.ProcessID); err == nil {
				var c, e, k, u syscall.Filetime
				if syscall.GetProcessTimes(h, &c, &e, &k, &u) == nil {
					ticks := ft64(k) + ft64(u) // по 100 нс
					cur[pid] = ticks
					if prev, ok := m.prevProc[pid]; ok && dt > 0 && ticks >= prev {
						p.CPU = 100 * float64(ticks-prev) / 1e7 / dt
					}
				}
				pmc := processMemoryCounters{Cb: uint32(unsafe.Sizeof(processMemoryCounters{}))}
				if r, _, _ := procGetProcessMemoryInfo.Call(uintptr(h), uintptr(unsafe.Pointer(&pmc)), uintptr(pmc.Cb)); r != 0 {
					p.MemMB = int(pmc.WorkingSetSize >> 20)
				}
				syscall.CloseHandle(h)
			}
			procs = append(procs, p)
		}
		syscall.CloseHandle(snap)
	}
	st.Top = topProcs(procs, 8)

	m.mu.Lock()
	m.prevProc, m.prevAt, m.stats = cur, now, st
	m.mu.Unlock()
}

func readUsers() map[string]string { return map[string]string{} }

func rebootCheck() error {
	return errors.New("перезагрузка из панели есть только на Linux-сервере")
}
func rebootNow() error { return rebootCheck() }
