package main

import (
    "context"
    "encoding/xml"
    "fmt"
    "log"
    "net/http"
    "os/exec"
    "strconv"
    "strings"
    "sync"
    "time"

    "github.com/libvirt/libvirt-go"
    "github.com/prometheus/client_golang/prometheus"
    "github.com/prometheus/client_golang/prometheus/promhttp"
)

/************************************************************
 *                 Prometheus Metrics
 ************************************************************/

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

    kvmCpuCores = prometheus.NewGaugeVec(
        prometheus.GaugeOpts{Name: "kvm_cpu_cores"},
        []string{"uuid"},
    )
    kvmCpuTime = prometheus.NewCounterVec(
        prometheus.CounterOpts{Name: "kvm_cpu_time_seconds"},
        []string{"uuid"},
    )

    // 新增 guest CPU（与 top 一致）
    kvmGuestCPUPercent = prometheus.NewGaugeVec(
        prometheus.GaugeOpts{Name: "kvm_guest_cpu_percent"},
        []string{"uuid"},
    )

    kvmIfaceRxBytes = prometheus.NewCounterVec(
        prometheus.CounterOpts{Name: "kvm_interface_rx_bytes_total"},
        []string{"uuid", "dev"},
    )
    kvmIfaceTxBytes = prometheus.NewCounterVec(
        prometheus.CounterOpts{Name: "kvm_interface_tx_bytes_total"},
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
    kvmDiskReadBytes = prometheus.NewCounterVec(
        prometheus.CounterOpts{Name: "kvm_disk_read_bytes_total"},
        []string{"uuid", "dev"},
    )
    kvmDiskWriteBytes = prometheus.NewCounterVec(
        prometheus.CounterOpts{Name: "kvm_disk_write_bytes_total"},
        []string{"uuid", "dev"},
    )
    kvmDiskReadIOPS = prometheus.NewCounterVec(
        prometheus.CounterOpts{Name: "kvm_disk_read_iops_total"},
        []string{"uuid", "dev"},
    )
    kvmDiskWriteIOPS = prometheus.NewCounterVec(
        prometheus.CounterOpts{Name: "kvm_disk_write_iops_total"},
        []string{"uuid", "dev"},
    )
    kvmDiskReadTime = prometheus.NewCounterVec(
        prometheus.CounterOpts{Name: "kvm_disk_read_time_total"},
        []string{"uuid", "dev"},
    )
    kvmDiskWriteTime = prometheus.NewCounterVec(
        prometheus.CounterOpts{Name: "kvm_disk_write_time_total"},
        []string{"uuid", "dev"},
    )
)

var uuidSet sync.Map

const dockerExecTimeout = 10 * time.Second

func dockerExec(args ...string) ([]byte, error) {
    ctx, cancel := context.WithTimeout(context.Background(), dockerExecTimeout)
    defer cancel()
    return exec.CommandContext(ctx, "docker", append([]string{"exec", "nova_libvirt"}, args...)...).Output()
}

/************************************************************
 *                   Guest CPU calc
 ************************************************************/

type CpuSample struct {
    TimeNano  uint64
    Timestamp int64
    Vcpus     uint64
}

var cpuSamples sync.Map

type CpuTimeSample struct {
    CpuTime uint64
}

var cpuTimeSamples sync.Map

// 从 nova_libvirt 容器里执行 virsh domstats 获取 cpu.time + vcpu
func readDomstatsCPU(uuid string) (cpuTime uint64, vcpus uint64, err error) {
    out, err := dockerExec("virsh", "domstats", uuid)
    if err != nil {
        return 0, 0, err
    }

    lines := strings.Split(string(out), "\n")
    for _, l := range lines {
        if strings.Contains(l, "vcpu.current=") {
            v := strings.TrimPrefix(l, "  vcpu.current=")
            vcpus, _ = strconv.ParseUint(strings.TrimSpace(v), 10, 64)
        }
    }

    for i := uint64(0); i < vcpus; i++ {
        prefix := fmt.Sprintf("  vcpu.%d.time=", i)
        for _, l := range lines {
            if strings.HasPrefix(l, prefix) {
                v := strings.TrimPrefix(l, prefix)
                t, _ := strconv.ParseUint(strings.TrimSpace(v), 10, 64)
                cpuTime += t
            }
        }
    }

    if vcpus == 0 {
        vcpus = 1
    }

    return cpuTime, vcpus, nil
}


// 使用两次采样计算 guest CPU%（与 top 一致）
func calcGuestCPUPercent(uuid string) (float64, error) {
    cpuTime, vcpus, err := readDomstatsCPU(uuid)
    if err != nil {
        return 0, err
    }

    now := time.Now().UnixNano()

    prevRaw, ok := cpuSamples.Load(uuid)
    cpuSamples.Store(uuid, CpuSample{
        TimeNano:  cpuTime,
        Timestamp: now,
        Vcpus:     vcpus,
    })

    if !ok {
        return 0, nil // 第一次无法算
    }

    prev := prevRaw.(CpuSample)

    deltaCpu := float64(cpuTime-prev.TimeNano) / 1e9
    deltaTime := float64(now-prev.Timestamp) / 1e9

    if deltaTime <= 0 || deltaCpu < 0 {
        return 0, nil
    }

    usage := (deltaCpu / deltaTime) / float64(vcpus) * 100

    if usage < 0 {
        usage = 0
    }
    if usage > 100 {
        usage = 100
    }

    return usage, nil
}

/************************************************************
 *                   Memory
 ************************************************************/

func collectMemory() {
    out, err := dockerExec("virsh", "list", "--uuid")

    if err != nil {
        log.Println("UUID list error:", err)
        return
    }

    uuids := strings.Split(strings.TrimSpace(string(out)), "\n")

    for _, uuid := range uuids {
        uuid = strings.TrimSpace(uuid)
        if uuid == "" {
            continue
        }

        statOut, err := dockerExec("virsh", "domstats", uuid, "--balloon")

        if err != nil {
            continue
        }

        var actual, unused uint64
        for _, line := range strings.Split(string(statOut), "\n") {
            if strings.Contains(line, "balloon.current=") {
                v, _ := strconv.ParseUint(strings.Split(line, "=")[1], 10, 64)
                actual = v * 1024
            }
            if strings.Contains(line, "balloon.unused=") {
                v, _ := strconv.ParseUint(strings.Split(line, "=")[1], 10, 64)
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

/************************************************************
 *                   CPU
 ************************************************************/

func collectCPU(dom libvirt.Domain) {
    info, err := dom.GetInfo()
    if err != nil {
        return
    }
    uuid, _ := dom.GetUUIDString()
    uuidSet.Store(uuid, true)

    kvmCpuCores.WithLabelValues(uuid).Set(float64(info.NrVirtCpu))

    // CPU time: delta mode (same pattern as disk/network)
    prevRaw, ok := cpuTimeSamples.Load(uuid)
    cpuTimeSamples.Store(uuid, CpuTimeSample{CpuTime: info.CpuTime})
    if ok {
        prev := prevRaw.(CpuTimeSample)
        deltaNs := int64(info.CpuTime) - int64(prev.CpuTime)
        if deltaNs > 0 {
            kvmCpuTime.WithLabelValues(uuid).Add(float64(deltaNs) / 1e9)
        }
    }

    // Guest CPU%
    guestCPU, err := calcGuestCPUPercent(uuid)
    if err == nil {
        kvmGuestCPUPercent.WithLabelValues(uuid).Set(guestCPU)
    }
}

/************************************************************
 *                   Network
 ************************************************************/

type InterfaceSample struct {
    RxBytes int64
    TxBytes int64
}

type DomainXML struct {
    Devices struct {
        Interfaces []struct {
            Target struct {
                Dev string `xml:"dev,attr"`
            } `xml:"target"`
        } `xml:"interface"`
    } `xml:"devices"`
}

var ifaceSamples sync.Map // key = uuid + ":" + dev

func collectInterface(dom libvirt.Domain) {
    xmlDesc, err := dom.GetXMLDesc(0)
    if err != nil {
        log.Println("获取网络 XML 失败:", err)
        return
    }

    var d DomainXML
    if err := xml.Unmarshal([]byte(xmlDesc), &d); err != nil {
        log.Println("XML 解析网络接口失败:", err)
        return
    }

    uuid, err := dom.GetUUIDString()
    if err != nil {
        log.Println("获取 UUID 失败:", err)
        return
    }

    for _, iface := range d.Devices.Interfaces {
        dev := iface.Target.Dev
        stats, err := dom.InterfaceStats(dev)
        if err != nil {
            log.Printf("InterfaceStats 失败 %s dev %s: %v", uuid, dev, err)
            continue
        }

        key := uuid + ":" + dev
        prevRaw, ok := ifaceSamples.Load(key)
        ifaceSamples.Store(key, InterfaceSample{
            RxBytes: stats.RxBytes,
            TxBytes: stats.TxBytes,
        })

        if !ok {
            // 第一次采样不计入
            continue
        }

        prev := prevRaw.(InterfaceSample)

        deltaRx := stats.RxBytes - prev.RxBytes
        deltaTx := stats.TxBytes - prev.TxBytes

        if deltaRx >= 0 {
            kvmIfaceRxBytes.WithLabelValues(uuid, dev).Add(float64(deltaRx))
        }
        if deltaTx >= 0 {
            kvmIfaceTxBytes.WithLabelValues(uuid, dev).Add(float64(deltaTx))
        }
    }
}

/************************************************************
 *                   Disk
 ************************************************************/

type DiskSample struct {
    RdBytes int64
    WrBytes int64
    RdReq   int64
    WrReq   int64
    RdTime  int64
    WrTime  int64
}

var diskSamples sync.Map // key = uuid + ":" + dev

type DiskXML struct {
    Devices struct {
        Disks []struct {
            Target struct {
                Dev string `xml:"dev,attr"`
            } `xml:"target"`
        } `xml:"disk"`
    } `xml:"devices"`
}

func collectDisk(dom libvirt.Domain) {
    xmlDesc, err := dom.GetXMLDesc(0)
    if err != nil {
        log.Println("获取 XML 失败:", err)
        return
    }

    var d DiskXML
    if err := xml.Unmarshal([]byte(xmlDesc), &d); err != nil {
        log.Println("XML 解析磁盘失败:", err)
        return
    }

    uuid, err := dom.GetUUIDString()
    if err != nil {
        log.Println("获取 UUID 失败:", err)
        return
    }

    if len(d.Devices.Disks) == 0 {
        return
    }

    for _, disk := range d.Devices.Disks {
        dev := disk.Target.Dev
        if dev == "" {
            continue
        }

        // ---------- 容量信息（Gauge，保持不变） ----------
        info, err := dom.GetBlockInfo(dev, 0)
        if err != nil || info == nil {
            continue
        }

        kvmDiskTotal.WithLabelValues(uuid, dev).Set(float64(info.Capacity))
        kvmDiskUsed.WithLabelValues(uuid, dev).Set(float64(info.Allocation))
        kvmDiskFree.WithLabelValues(uuid, dev).Set(float64(info.Capacity - info.Allocation))

        // ---------- IO 统计（Counter，必须算 delta） ----------
        stats, err := dom.BlockStatsFlags(dev, 0)
        if err != nil {
            continue
        }

        key := uuid + ":" + dev

        prevRaw, ok := diskSamples.Load(key)
        diskSamples.Store(key, DiskSample{
            RdBytes: stats.RdBytes,
            WrBytes: stats.WrBytes,
            RdReq:   stats.RdReq,
            WrReq:   stats.WrReq,
            RdTime:  stats.RdTotalTimes,
            WrTime:  stats.WrTotalTimes,
        })

        // 第一次采样，不能算速率
        if !ok {
            continue
        }

        prev := prevRaw.(DiskSample)

        // ---------- 计算 delta ----------
        deltaRdBytes := stats.RdBytes - prev.RdBytes
        deltaWrBytes := stats.WrBytes - prev.WrBytes
        deltaRdReq := stats.RdReq - prev.RdReq
        deltaWrReq := stats.WrReq - prev.WrReq
        deltaRdTime := stats.RdTotalTimes - prev.RdTime
        deltaWrTime := stats.WrTotalTimes - prev.WrTime

        // ---------- 写 Prometheus counter ----------
        if deltaRdBytes >= 0 {
            kvmDiskReadBytes.WithLabelValues(uuid, dev).Add(float64(deltaRdBytes))
        }
        if deltaWrBytes >= 0 {
            kvmDiskWriteBytes.WithLabelValues(uuid, dev).Add(float64(deltaWrBytes))
        }
        if deltaRdReq >= 0 {
            kvmDiskReadIOPS.WithLabelValues(uuid, dev).Add(float64(deltaRdReq))
        }
        if deltaWrReq >= 0 {
            kvmDiskWriteIOPS.WithLabelValues(uuid, dev).Add(float64(deltaWrReq))
        }
        if deltaRdTime >= 0 {
            kvmDiskReadTime.WithLabelValues(uuid, dev).Add(float64(deltaRdTime))
        }
        if deltaWrTime >= 0 {
            kvmDiskWriteTime.WithLabelValues(uuid, dev).Add(float64(deltaWrTime))
        }
    }
}

/************************************************************
 *                   Collect All
 ************************************************************/

func collectAll(conn *libvirt.Connect) {
    collectMemory()
    domains, err := conn.ListAllDomains(0)
    if err != nil {
        log.Println("ListAllDomains 失败:", err)
        return
    }
    for _, d := range domains {
        state, _, err := d.GetState()
        if err != nil || state != libvirt.DOMAIN_RUNNING {
            continue
        }
        collectCPU(d)
        collectInterface(d)
        collectDisk(d)
    }
}

/************************************************************
 *                   Libvirt Connection Management
 ************************************************************/

var (
    connMu      sync.Mutex
    libvirtConn *libvirt.Connect
    libvirtURI  = "qemu+tcp://172.16.1.100/system"
)

func getConnection() (*libvirt.Connect, error) {
    connMu.Lock()
    defer connMu.Unlock()

    if libvirtConn != nil {
        alive, err := libvirtConn.IsAlive()
        if err == nil && alive {
            return libvirtConn, nil
        }
        log.Println("Libvirt 连接已断开，正在重连...")
        libvirtConn.Close()
        libvirtConn = nil
    }

    conn, err := libvirt.NewConnect(libvirtURI)
    if err != nil {
        return nil, fmt.Errorf("libvirt 重连失败: %w", err)
    }
    log.Println("Libvirt 连接已建立")
    libvirtConn = conn
    return libvirtConn, nil
}

/************************************************************
 *                   HTTP Server
 ************************************************************/

func main() {
    prometheus.MustRegister(
        kvmMemTotal, kvmMemUsed, kvmMemFree,
        kvmCpuCores, kvmCpuTime,
        kvmGuestCPUPercent,
        kvmIfaceRxBytes, kvmIfaceTxBytes,
        kvmDiskTotal, kvmDiskUsed, kvmDiskFree,
        kvmDiskReadBytes, kvmDiskWriteBytes,
        kvmDiskReadIOPS, kvmDiskWriteIOPS,
        kvmDiskReadTime, kvmDiskWriteTime,
    )

    // 验证初始连接
    conn, err := getConnection()
    if err != nil {
        log.Fatal(err)
    }
    _ = conn

    http.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
        conn, err := getConnection()
        if err != nil {
            log.Println("获取 libvirt 连接失败:", err)
            // 连接失败时仍采集内存指标（不依赖 libvirt 连接）
            collectMemory()
            promhttp.Handler().ServeHTTP(w, r)
            return
        }
        collectAll(conn)
        promhttp.Handler().ServeHTTP(w, r)
    })

    log.Println("Exporter running at :9101/metrics")
    log.Fatal(http.ListenAndServe(":9101", nil))
}
