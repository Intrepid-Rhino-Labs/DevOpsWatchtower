package collect

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// userHZ converts the clock ticks in /proc/stat and /proc/<pid>/stat to seconds. Linux fixes USER_HZ at 100
// on every architecture we target, and reading sysconf(_SC_CLK_TCK) would need cgo.
const userHZ = 100

// sectorBytes is the unit of /proc/diskstats sector counts, 512 whatever the device's real sector size.
const sectorBytes = 512

var errFormat = errors.New("unexpected format")

// CPUTimes are cumulative seconds per mode from the aggregate "cpu" line of /proc/stat.
type CPUTimes struct {
	User, Nice, System, Idle, IOWait, IRQ, SoftIRQ, Steal float64
}

func (c CPUTimes) Total() float64 {
	return c.User + c.Nice + c.System + c.Idle + c.IOWait + c.IRQ + c.SoftIRQ + c.Steal
}

// Stat is what the agent takes from /proc/stat.
type Stat struct {
	CPU             CPUTimes
	CPUCount        int
	ContextSwitches uint64
	Forks           uint64
	BootTime        uint64
	ProcsRunning    uint64
	ProcsBlocked    uint64
}

func parseStat(data []byte) (Stat, error) {
	var st Stat
	sawCPU := false
	for line := range bytes.Lines(data) {
		fields := strings.Fields(string(line))
		if len(fields) < 2 {
			continue
		}
		switch {
		case fields[0] == "cpu":
			if len(fields) < 9 {
				return st, fmt.Errorf("/proc/stat cpu line: %w", errFormat)
			}
			var v [8]float64
			for i := range v {
				n, err := strconv.ParseUint(fields[i+1], 10, 64)
				if err != nil {
					return st, fmt.Errorf("/proc/stat cpu field %d: %w", i+1, err)
				}
				v[i] = float64(n) / userHZ
			}
			st.CPU = CPUTimes{User: v[0], Nice: v[1], System: v[2], Idle: v[3], IOWait: v[4], IRQ: v[5], SoftIRQ: v[6], Steal: v[7]}
			sawCPU = true
		case strings.HasPrefix(fields[0], "cpu"):
			st.CPUCount++
		case fields[0] == "ctxt":
			st.ContextSwitches, _ = strconv.ParseUint(fields[1], 10, 64)
		case fields[0] == "processes":
			st.Forks, _ = strconv.ParseUint(fields[1], 10, 64)
		case fields[0] == "btime":
			st.BootTime, _ = strconv.ParseUint(fields[1], 10, 64)
		case fields[0] == "procs_running":
			st.ProcsRunning, _ = strconv.ParseUint(fields[1], 10, 64)
		case fields[0] == "procs_blocked":
			st.ProcsBlocked, _ = strconv.ParseUint(fields[1], 10, 64)
		}
	}
	if !sawCPU {
		return st, fmt.Errorf("/proc/stat has no cpu line: %w", errFormat)
	}
	return st, nil
}

// Meminfo values are bytes.
type Meminfo struct {
	Total, Free, Available, Buffers, Cached, SReclaimable, Shmem, SwapTotal, SwapFree uint64
}

// Used matches procps-ng 4 free: total minus available.
func (m Meminfo) Used() uint64 { return sub(m.Total, m.Available) }

// BuffCache matches the buff/cache column of free.
func (m Meminfo) BuffCache() uint64 { return m.Buffers + m.Cached + m.SReclaimable }

func (m Meminfo) SwapUsed() uint64 { return sub(m.SwapTotal, m.SwapFree) }

func sub(a, b uint64) uint64 {
	if b > a {
		return 0
	}
	return a - b
}

func parseMeminfo(data []byte) (Meminfo, error) {
	var m Meminfo
	fields := map[string]*uint64{
		"MemTotal": &m.Total, "MemFree": &m.Free, "MemAvailable": &m.Available, "Buffers": &m.Buffers,
		"Cached": &m.Cached, "SReclaimable": &m.SReclaimable, "Shmem": &m.Shmem,
		"SwapTotal": &m.SwapTotal, "SwapFree": &m.SwapFree,
	}
	for line := range bytes.Lines(data) {
		name, rest, ok := strings.Cut(string(line), ":")
		if !ok {
			continue
		}
		dst, want := fields[name]
		if !want {
			continue
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			return m, fmt.Errorf("/proc/meminfo %s: %w", name, errFormat)
		}
		n, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			return m, fmt.Errorf("/proc/meminfo %s: %w", name, err)
		}
		if len(f) > 1 && f[1] == "kB" {
			n *= 1024
		}
		*dst = n
	}
	if m.Total == 0 {
		return m, fmt.Errorf("/proc/meminfo has no MemTotal: %w", errFormat)
	}
	return m, nil
}

type Loadavg struct {
	Load1, Load5, Load15 float64
}

func parseLoadavg(data []byte) (Loadavg, error) {
	f := strings.Fields(string(data))
	if len(f) < 3 {
		return Loadavg{}, fmt.Errorf("/proc/loadavg: %w", errFormat)
	}
	var v [3]float64
	for i := range v {
		n, err := strconv.ParseFloat(f[i], 64)
		if err != nil {
			return Loadavg{}, fmt.Errorf("/proc/loadavg: %w", err)
		}
		v[i] = n
	}
	return Loadavg{v[0], v[1], v[2]}, nil
}

// Pressure is one /proc/pressure file. TotalSeconds is cumulative stall time.
type Pressure struct {
	SomeAvg10, FullAvg10         float64
	SomeTotalSecs, FullTotalSecs float64
	HasFull                      bool
}

func parsePressure(data []byte) (Pressure, error) {
	var p Pressure
	sawSome := false
	for line := range bytes.Lines(data) {
		f := strings.Fields(string(line))
		if len(f) == 0 {
			continue
		}
		var avg10, total float64
		for _, kv := range f[1:] {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return p, fmt.Errorf("pressure field %q: %w", kv, errFormat)
			}
			switch k {
			case "avg10":
				n, err := strconv.ParseFloat(v, 64)
				if err != nil {
					return p, fmt.Errorf("pressure avg10: %w", err)
				}
				avg10 = n
			case "total":
				n, err := strconv.ParseUint(v, 10, 64)
				if err != nil {
					return p, fmt.Errorf("pressure total: %w", err)
				}
				total = float64(n) / 1e6
			}
		}
		switch f[0] {
		case "some":
			p.SomeAvg10, p.SomeTotalSecs, sawSome = avg10, total, true
		case "full":
			p.FullAvg10, p.FullTotalSecs, p.HasFull = avg10, total, true
		}
	}
	if !sawSome {
		return p, fmt.Errorf("pressure file has no some line: %w", errFormat)
	}
	return p, nil
}

type NetDev struct {
	Name                                  string
	RxBytes, RxPackets, RxErrors, RxDrops uint64
	TxBytes, TxPackets, TxErrors, TxDrops uint64
}

func parseNetDev(data []byte) ([]NetDev, error) {
	var out []NetDev
	for line := range bytes.Lines(data) {
		name, rest, ok := strings.Cut(string(line), ":")
		if !ok {
			continue
		}
		f := strings.Fields(rest)
		if len(f) < 16 {
			continue
		}
		var v [16]uint64
		for i := range v {
			n, err := strconv.ParseUint(f[i], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("/proc/net/dev %s: %w", strings.TrimSpace(name), err)
			}
			v[i] = n
		}
		out = append(out, NetDev{
			Name:    strings.TrimSpace(name),
			RxBytes: v[0], RxPackets: v[1], RxErrors: v[2], RxDrops: v[3],
			TxBytes: v[8], TxPackets: v[9], TxErrors: v[10], TxDrops: v[11],
		})
	}
	return out, nil
}

// DiskStat holds one /proc/diskstats line, with sectors converted to bytes and milliseconds to seconds.
type DiskStat struct {
	Name                  string
	Reads, Writes         uint64
	ReadBytes, WriteBytes uint64
	BusySecs              float64
}

func parseDiskstats(data []byte) ([]DiskStat, error) {
	var out []DiskStat
	for line := range bytes.Lines(data) {
		f := strings.Fields(string(line))
		if len(f) < 14 {
			continue
		}
		var v [11]uint64
		for i := range v {
			n, err := strconv.ParseUint(f[i+3], 10, 64)
			if err != nil {
				return nil, fmt.Errorf("/proc/diskstats %s: %w", f[2], err)
			}
			v[i] = n
		}
		out = append(out, DiskStat{
			Name:  f[2],
			Reads: v[0], ReadBytes: v[2] * sectorBytes,
			Writes: v[4], WriteBytes: v[6] * sectorBytes,
			BusySecs: float64(v[9]) / 1000,
		})
	}
	return out, nil
}

type Mount struct {
	Source, Point, FSType string
}

func parseMounts(data []byte) []Mount {
	var out []Mount
	for line := range bytes.Lines(data) {
		f := strings.Fields(string(line))
		if len(f) < 3 {
			continue
		}
		out = append(out, Mount{Source: unescapeMount(f[0]), Point: unescapeMount(f[1]), FSType: f[2]})
	}
	return out
}

// unescapeMount undoes the octal escapes (\040 for a space) the kernel writes in /proc/self/mounts.
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// ProcStat is the part of /proc/<pid>/stat the agent reads.
type ProcStat struct {
	Comm    string
	State   byte
	CPUSecs float64
}

func parseProcStat(data []byte) (ProcStat, error) {
	s := string(data)
	open := strings.IndexByte(s, '(')
	closing := strings.LastIndexByte(s, ')')
	if open < 0 || closing < open {
		return ProcStat{}, fmt.Errorf("/proc/<pid>/stat comm: %w", errFormat)
	}
	rest := strings.Fields(s[closing+1:])
	// rest[0] is field 3 (state); utime and stime are fields 14 and 15.
	if len(rest) < 13 || len(rest[0]) != 1 {
		return ProcStat{}, fmt.Errorf("/proc/<pid>/stat fields: %w", errFormat)
	}
	utime, err1 := strconv.ParseUint(rest[11], 10, 64)
	stime, err2 := strconv.ParseUint(rest[12], 10, 64)
	if err := errors.Join(err1, err2); err != nil {
		return ProcStat{}, fmt.Errorf("/proc/<pid>/stat cpu: %w", err)
	}
	return ProcStat{Comm: s[open+1 : closing], State: rest[0][0], CPUSecs: float64(utime+stime) / userHZ}, nil
}

// parseStatmResident returns the resident page count, the second field of /proc/<pid>/statm.
func parseStatmResident(data []byte) (uint64, error) {
	f := strings.Fields(string(data))
	if len(f) < 2 {
		return 0, fmt.Errorf("/proc/<pid>/statm: %w", errFormat)
	}
	return strconv.ParseUint(f[1], 10, 64)
}

// parseFileNr returns allocated and maximum file handles from /proc/sys/fs/file-nr.
func parseFileNr(data []byte) (allocated, max uint64, err error) {
	f := strings.Fields(string(data))
	if len(f) < 3 {
		return 0, 0, fmt.Errorf("/proc/sys/fs/file-nr: %w", errFormat)
	}
	allocated, err1 := strconv.ParseUint(f[0], 10, 64)
	max, err2 := strconv.ParseUint(f[2], 10, 64)
	return allocated, max, errors.Join(err1, err2)
}

func parseUptime(data []byte) (float64, error) {
	f := strings.Fields(string(data))
	if len(f) < 1 {
		return 0, fmt.Errorf("/proc/uptime: %w", errFormat)
	}
	return strconv.ParseFloat(f[0], 64)
}

// parseOSRelease returns PRETTY_NAME, or NAME and VERSION_ID, from /etc/os-release.
func parseOSRelease(data []byte) string {
	vals := map[string]string{}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), "=")
		if !ok {
			continue
		}
		vals[k] = strings.Trim(v, `"'`)
	}
	if v := vals["PRETTY_NAME"]; v != "" {
		return v
	}
	return strings.TrimSpace(vals["NAME"] + " " + vals["VERSION_ID"])
}
