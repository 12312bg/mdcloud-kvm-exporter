package main

import (
    "encoding/xml"
    "log"
    "net/http"
    "os/exec"
    "strconv"
    "strings"
    "sync"

    "github.com/libvirt/libvirt-go"
    "github.com/prometheus/client_golang/prometheus"
    "github.com/prometheus/client_golang/prometheus/promhttp"
)

/****************** Prometheus Metrics ********************/

var (
    kvmMemTotal = prometheus.NewGaugeVec(
        prometheus.GaugeOpts{Name: "kvm_mem_total_bytes"},
        []string{"uuid"},
    )

    kvmMemUsed = prometheus.NewGaugeVec(
        prometheus.GaugeOpts{Name: "kvm_mem_used_bytes"},
        []string{"uuid"},
    )

    kvmMemFree = prometheus.NewGaugeVec(
        prometheus.GaugeOpts{Name: "kvm_mem_free_bytes"},
        []string{"uuid"},
    )

    kvmCpuUsage = prometheus.NewGaugeVec(
        prometheus.GaugeOpts{Name: "kvm_cpu_usage_percent"},
        []string{"uuid"},
    )

    kvmCpuCore = prometheus.NewGaugeVec(
        prometheus.GaugeOpts{Name: "kvm_cpu_cores"},
        []string{"uuid"},
    )

    kvmCpuTime = prometheus.NewGaugeVec(
        prometheus.GaugeOpts{Name: "kvm_cpu_time_seconds"},
        []string{"uuid"},
    )

    kvmIfaceRxBytes = prometheus.NewGaugeVec(
        prometheus.GaugeOpts{Name: "kvm_interface_rx_bytes"},
        []string{"uuid", "dev"},
    )

    kvmIfaceTxBytes = prometheus.NewGaugeVec(
        prometheus.GaugeOpts{Name: "kvm_interface_tx_bytes"},
        []string{"uuid", "dev"},
    )

    kvmDiskTotal = prometheus.NewGaugeVec(
        prometheus.GaugeOpts{Name: "kvm_disk_total_bytes"},
        []string{"uuid", "dev"},
    )

    kvmDiskUsed = prometheus.NewGaugeVec(
        prometheus.GaugeOpts{Name: "kvm_disk_used_bytes"},
        []string{"uuid", "dev"},
    )

    kvmDiskFree = prometheus.NewGaugeVec(
        prometheus.GaugeOpts{Name: "kvm_disk_free_bytes"},
        []string{"uuid", "dev"},
    )

    kvmDiskReadBytes = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{Name: "kvm_disk_read_bytes_total"},
	[]string{"uuid", "dev"},
    )

    kvmDiskWriteBytes = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{Name: "kvm_disk_write_bytes_total"},
	[]string{"uuid", "dev"},
    )

    kvmDiskReadIOPS = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{Name: "kvm_disk_read_iops_total"},
	[]string{"uuid", "dev"},
    )

    kvmDiskWriteIOPS = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{Name: "kvm_disk_write_iops_total"},
	[]string{"uuid", "dev"},
    )

    kvmDiskReadTime = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{Name: "kvm_disk_read_time_total"},
	[]string{"uuid", "dev"},
    )

    kvmDiskWriteTime = prometheus.NewGaugeVec(
	prometheus.GaugeOpts{Name: "kvm_disk_write_time_total"},
	[]string{"uuid", "dev"},
    )
)


var cpuLastTime sync.Map
// set of existing UUIDs to cleanup old metrics
var (
    uuidSet sync.Map
)

/****************** Clean deleted VM UUID ********************/
func clearStaleUUID(current map[string]bool) {
    uuidSet.Range(func(key, _ interface{}) bool {
        u := key.(string)
        if !current[u] {
            kvmMemTotal.DeleteLabelValues(u)
            kvmMemUsed.DeleteLabelValues(u)
            kvmMemFree.DeleteLabelValues(u)
            kvmCpuCore.DeleteLabelValues(u)
            kvmCpuTime.DeleteLabelValues(u)
            uuidSet.Delete(u)
        }
        return true
    })
}

/****************** MEMORY via virsh domstats ********************/

func collectMemoryVirsh() {
    // 1. 获取全部UUID
    listCmd := exec.Command("docker", "exec", "nova_libvirt", "virsh", "list", "--uuid")
    listOut, err := listCmd.Output()
    if err != nil {
        log.Println("UUID list error:", err)
        return
    }

    uuids := strings.Split(strings.TrimSpace(string(listOut)), "\n")

    // 2. 遍历每一个UUID
    for _, uuid := range uuids {
        uuid = strings.TrimSpace(uuid)
        if uuid == "" {
            continue
        }

        cmd := exec.Command("docker", "exec", "nova_libvirt", "virsh", "domstats", uuid, "--balloon")
        out, err := cmd.Output()
        if err != nil {
            log.Println("domstats error for", uuid, err)
            continue
        }

        var actual, unused uint64

        lines := strings.Split(string(out), "\n")
        for _, line := range lines {

            if strings.Contains(line, "balloon.current=") {
                parts := strings.Split(line, "=")
                v, _ := strconv.ParseUint(parts[1], 10, 64)
                actual = v * 1024
            }

            if strings.Contains(line, "balloon.unused=") {
                parts := strings.Split(line, "=")
                v, _ := strconv.ParseUint(parts[1], 10, 64)
                unused = v * 1024
            }
        }

        if actual > 0 {
            used := actual - unused
            kvmMemTotal.WithLabelValues(uuid).Set(float64(actual))
            kvmMemUsed.WithLabelValues(uuid).Set(float64(used))
            kvmMemFree.WithLabelValues(uuid).Set(float64(unused))
        }
    }
}

/****************** CPU ********************/

func collectCPU(domain libvirt.Domain) {
    info, err := domain.GetInfo()
    if err != nil {
        return
    }
    uuid, _ := domain.GetUUIDString()
    uuidSet.Store(uuid, true)

    current := float64(info.CpuTime) / 1e9
    cores := float64(info.NrVirtCpu)
    if cores < 1 {
        cores = 1
    }

    if last, ok := cpuLastTime.Load(uuid); ok {
        delta := current - last.(float64)
        usage := (delta / cores) * 100
        if usage < 0 { usage = 0 }
        if usage > 100 { usage = 100 }
        kvmCpuUsage.WithLabelValues(uuid).Set(usage)
    } else {
        // 第一次采集就展示0
        kvmCpuUsage.WithLabelValues(uuid).Set(0)
    }

    cpuLastTime.Store(uuid, current)
    kvmCpuCore.WithLabelValues(uuid).Set(cores)
    kvmCpuTime.WithLabelValues(uuid).Set(current)
}

/****************** INTERFACE ********************/

type DomainXML struct {
    Devices struct {
        Interfaces []struct {
            Target struct{ Dev string `xml:"dev,attr"` } `xml:"target"`
        } `xml:"interface"`
    } `xml:"devices"`
}

func collectInterface(domain libvirt.Domain) {
    xmlDesc, _ := domain.GetXMLDesc(0)
    var d DomainXML
    if xml.Unmarshal([]byte(xmlDesc), &d) != nil {
        return
    }
    uuid, _ := domain.GetUUIDString()
    uuidSet.Store(uuid, true)

    for _, iface := range d.Devices.Interfaces {
        stats, err := domain.InterfaceStats(iface.Target.Dev)
        if err != nil {
            continue
        }
        kvmIfaceRxBytes.WithLabelValues(uuid, iface.Target.Dev).Set(float64(stats.RxBytes))
        kvmIfaceTxBytes.WithLabelValues(uuid, iface.Target.Dev).Set(float64(stats.TxBytes))
    }
}

/****************** DISK ********************/
type DiskXML struct {
    Devices struct {
        Disks []struct {
            Target struct {
                Dev string `xml:"dev,attr"`
            } `xml:"target"`
        } `xml:"disk"`
    } `xml:"devices"`
}

func collectDisk(domain libvirt.Domain) {
    xmlDesc, _ := domain.GetXMLDesc(0)
    var d DiskXML
    if xml.Unmarshal([]byte(xmlDesc), &d) != nil {
        return
    }
    uuid, _ := domain.GetUUIDString()
    uuidSet.Store(uuid, true)

    for _, disk := range d.Devices.Disks {

        // ① 读容量、已用、剩余
        info, err := domain.GetBlockInfo(disk.Target.Dev, 0)
        if err == nil {
            kvmDiskTotal.WithLabelValues(uuid, disk.Target.Dev).Set(float64(info.Capacity))
            kvmDiskUsed.WithLabelValues(uuid, disk.Target.Dev).Set(float64(info.Allocation))
            kvmDiskFree.WithLabelValues(uuid, disk.Target.Dev).Set(float64(info.Capacity - info.Allocation))
        }

        // ② 读IO性能指标
        stats, err := domain.BlockStatsFlags(disk.Target.Dev, 0)
        if err == nil {
            kvmDiskReadBytes.WithLabelValues(uuid, disk.Target.Dev).Set(float64(stats.RdBytes))
            kvmDiskWriteBytes.WithLabelValues(uuid, disk.Target.Dev).Set(float64(stats.WrBytes))

            kvmDiskReadIOPS.WithLabelValues(uuid, disk.Target.Dev).Set(float64(stats.RdReq))
            kvmDiskWriteIOPS.WithLabelValues(uuid, disk.Target.Dev).Set(float64(stats.WrReq))

            kvmDiskReadTime.WithLabelValues(uuid, disk.Target.Dev).Set(float64(stats.RdTotalTimes))
            kvmDiskWriteTime.WithLabelValues(uuid, disk.Target.Dev).Set(float64(stats.WrTotalTimes))
        }
    }
}

/****************** ALL ********************/
func collectAll(conn *libvirt.Connect) {
    currentUUID := map[string]bool{}

    collectMemoryVirsh()

    domains, _ := conn.ListAllDomains(0)
    for _, d := range domains {
        uuid, _ := d.GetUUIDString()
        currentUUID[uuid] = true

        collectCPU(d)
        collectInterface(d)
        collectDisk(d)
    }

    clearStaleUUID(currentUUID)
}

/****************** HTTP ********************/
func main() {

    prometheus.MustRegister(
        kvmMemTotal, kvmMemUsed, kvmMemFree,
        kvmCpuUsage,kvmCpuCore, kvmCpuTime,
        kvmIfaceRxBytes, kvmIfaceTxBytes,
        kvmDiskTotal, kvmDiskUsed, kvmDiskFree,
	kvmDiskReadBytes, kvmDiskWriteBytes,
	kvmDiskReadIOPS, kvmDiskWriteIOPS,
	kvmDiskReadTime, kvmDiskWriteTime,
    )

    conn, err := libvirt.NewConnect("qemu+tcp://192.168.52.130/system")
    if err != nil {
        log.Fatal(err)
    }

    http.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
        collectAll(conn)
        promhttp.Handler().ServeHTTP(w, r)
    })

    log.Println("Exporter running on :9101/metrics")
    log.Fatal(http.ListenAndServe(":9101", nil))
}
