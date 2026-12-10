package api

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"strings"

	// "github.com/wasmup/metrics"

	routing "github.com/julienschmidt/httprouter"
)

//

// This function implements GET /usage
// It provides the CPU, RAM and Storage (e.g. Disk) usage
func ResourceUsage(resp http.ResponseWriter, req *http.Request, params routing.Params) {

	// temp	:= execOnHost( "vcgencmd measure_temp | egrep -o '[0-9]*\\.[0-9]*'");
	// tempInt, _	:= strconv.ParseInt( execOnHost( `cat /sys/class/thermal/thermal_zone0/temp`), 10, 64);
	// temp	:=	string( tempInt / 1000);
	temp, _ := execOnHost(`echo "$(($(cat /sys/class/thermal/thermal_zone0/temp)/1000))"`)
	// config	:= execOnHost( "vcgencmd get_config int");

	//

	// clocks := map[string]int{
	// 	"arm"	: 0,
	// 	"core"	: 0,
	// 	"h264"	: 0,
	// 	"isp"	: 0,
	// 	"v3d"	: 0,
	// 	"uart"	: 0,
	// 	"pwm"	: 0,
	// 	"emmc"	: 0,
	// 	"pixel"	: 0,
	// 	"vec"	: 0,
	// 	"hdmi"	: 0,
	// 	"dpi"	: 0,
	// }

	// for i := range clocks {
	// 	res	:= execOnHost( "vcgencmd measure_clock "+ i +" | cut -f2 -d \"=\"", resp);
	// 	// clocks[i], _ = strconv.ParseInt( string( res), 10, 64)
	// 	clocks[i], _ = strconv.Atoi( res)
	// 	clocks[i] 	/= 1000000 //Calculate in MHz
	// }

	/*------------*/

	// volts := map[string]string{ "core" : "0", "sdram_c" : "0", "sdram_i" : "0", "sdram_p" : "0"}
	// for i := range volts {
	// 	volts[i] = execOnHost( "vcgencmd measure_volts "+ i +" | egrep -o '[0-9]*\\.[0-9]*'", resp);
	// }

	//

	// mem_alloc := map[string]string{ "arm" : "0", "gpu" : "0"}
	// for i := range mem_alloc {
	// 	mem_alloc[i] = execOnHost( "vcgencmd get_mem "+ i +" | cut -f2 -d \"=\"", resp);
	// }

	//

	outc, _ := exeCmd("df -B 1 /")
	disk := map[string]string{
		"device":     "",
		"size":       "",
		"used":       "",
		"available":  "",
		"percent":    "",
		"mountpoint": "",
	}

	lines := strings.Split(strings.TrimSpace(outc), "\n")
	if len(lines) > 1 {
		if dres := strings.Fields(lines[1]); len(dres) >= 6 {
			disk["device"] = dres[0]
			disk["size"] = dres[1]
			disk["used"] = dres[2]
			disk["available"] = dres[3]
			disk["percent"] = dres[4]
			disk["mountpoint"] = dres[5]
		}
	}

	//

	//cpuUsage := exeCmd( "grep 'cpu ' /proc/stat | awk '{usage=(($2+$4)*100/($2+$4+$5))} END {printf int(usage)}'", resp);
	//cpuUsage := exeCmd( "awk '{u=$2+$4; t=$2+$4+$5; if (NR==1){u1=u; t1=t;} else printf int(($2+$4-u1) * 100 / (t-t1)); }' <(grep 'cpu ' /proc/stat) <(sleep 1;grep 'cpu ' /proc/stat)", resp);
	//cpuUsage := exeCmd( "top -bn1 | grep \"Cpu(s)\" | sed \"s/.*, *\\([0-9.]*\\)%* id.*/\\1/\" | awk '{printf (100 - $1)}'", resp);
	//cpuUsage := exeCmd( "top -bn1 | grep \"Cpu(s)\" | sed \"s/.*, *\\\\([0-9.]*\\\\)%* id.*/\\\\1/\" | awk '{print int( 100 - $1)}'", resp);
	cpuUsage, _ := execOnHost(`top -bn1 | grep "Cpu(s)" | sed "s/.*, *\([0-9.]*\)%* id.*/\1/" | awk '{print int( 100 - $1)}'`)

	//

	mem_usage := map[string]string{
		"total": "",
		"used":  "",
	}

	if total, used, err := memUsage(); err == nil {
		mem_usage["total"] = strconv.FormatUint(total, 10)
		mem_usage["used"] = strconv.FormatUint(used, 10)
	} else {
		log.Printf("[ERR  ] reading memory usage: %s", err.Error())
	}

	//

	out := map[string]interface{}{
		"temp": temp,
		// "config"	:	config,
		// "clocks"	:	clocks,
		// "volts"		:	volts,
		// "mem_alloc"	:	mem_alloc,
		"disk":      disk,
		"cpu_usage": cpuUsage,
		"mem_usage": mem_usage,
	}

	outJson, err := json.Marshal(out)
	if err != nil {
		log.Printf("[ERR  ] %s", err.Error())
	}

	resp.Write([]byte(outJson))
}

// memUsage returns the total and the used memory in KiB, the unit "free"
// printed, which the dashboard divides by 1024 for MB.
//
// It reads /proc/meminfo instead of running "free": the container is based on
// debian:trixie-slim, which has no procps (ubuntu:22.04 had it), and reading
// the file needs no extra process. /proc/meminfo in the container shows the
// host's memory, exactly what "free" showed.
//
// used = MemTotal - MemAvailable, the same as "free" from procps 4. Kernels
// older than 3.14 have no MemAvailable; MemFree + Buffers + Cached is the
// estimate "free" used there.
func memUsage() (total, used uint64, err error) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, 0, err
	}
	return parseMeminfo(string(data))
}

// parseMeminfo does the work of memUsage on the content of /proc/meminfo.
func parseMeminfo(data string) (total, used uint64, err error) {
	fields := map[string]uint64{}
	for _, line := range strings.Split(data, "\n") {
		// e.g. "MemAvailable:    3046524 kB"
		parts := strings.Fields(line)
		if len(parts) < 2 {
			continue
		}
		if v, err := strconv.ParseUint(parts[1], 10, 64); err == nil {
			fields[strings.TrimSuffix(parts[0], ":")] = v
		}
	}

	total, ok := fields["MemTotal"]
	if !ok || total == 0 {
		return 0, 0, fmt.Errorf("no MemTotal in /proc/meminfo")
	}
	available, ok := fields["MemAvailable"]
	if !ok {
		available = fields["MemFree"] + fields["Buffers"] + fields["Cached"]
	}
	if available > total {
		available = total
	}
	return total, total - available, nil
}

//
