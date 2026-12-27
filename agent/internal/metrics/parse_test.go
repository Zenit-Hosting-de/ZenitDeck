package metrics

import (
	"reflect"
	"strings"
	"testing"
)

func TestParseProcStat(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    CPUTimes
		wantErr bool
	}{
		{
			name: "modern kernel",
			in:   "cpu  100 5 50 1000 20 3 7 15 0 0\ncpu0 50 2 25 500 10 1 3 7 0 0\nintr 1 2 3\n",
			want: CPUTimes{User: 100, Nice: 5, System: 50, Idle: 1000, IOWait: 20, IRQ: 3, SoftIRQ: 7, Steal: 15},
		},
		{
			name: "old kernel without steal",
			in:   "cpu 10 0 5 100 1 0 0\n",
			want: CPUTimes{User: 10, System: 5, Idle: 100, IOWait: 1},
		},
		{name: "per cpu only", in: "cpu0 1 2 3 4 5\n", wantErr: true},
		{name: "short", in: "cpu 1 2 3\n", wantErr: true},
		{name: "garbage", in: "cpu 1 x 3 4 5\n", wantErr: true},
		{name: "empty", in: "", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseProcStat(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestParseLoadAvg(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    LoadAvg
		wantErr bool
	}{
		{name: "normal", in: "0.52 0.58 0.59 2/1234 56789\n", want: LoadAvg{0.52, 0.58, 0.59}},
		{name: "short", in: "0.52 0.58\n", wantErr: true},
		{name: "bad", in: "a b c\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseLoadAvg(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestParseMemInfo(t *testing.T) {
	const ki = 1024
	tests := []struct {
		name    string
		in      string
		want    MemInfo
		wantErr bool
	}{
		{
			name: "with MemAvailable",
			in: `MemTotal:        8000 kB
MemFree:         1000 kB
MemAvailable:    6000 kB
Buffers:          500 kB
Cached:          3000 kB
SwapTotal:       2000 kB
SwapFree:        1500 kB
HugePages_Total:    0
`,
			want: MemInfo{Total: 8000 * ki, Available: 6000 * ki, Used: 2000 * ki, SwapTotal: 2000 * ki, SwapUsed: 500 * ki},
		},
		{
			name: "without MemAvailable",
			in:   "MemTotal: 8000 kB\nMemFree: 1000 kB\nBuffers: 500 kB\nCached: 2000 kB\nSReclaimable: 500 kB\nSwapTotal: 0 kB\nSwapFree: 0 kB\n",
			want: MemInfo{Total: 8000 * ki, Available: 4000 * ki, Used: 4000 * ki},
		},
		{
			name: "available exceeds total is clamped",
			in:   "MemTotal: 100 kB\nMemAvailable: 200 kB\nSwapTotal: 10 kB\nSwapFree: 20 kB\n",
			want: MemInfo{Total: 100 * ki, Available: 100 * ki, Used: 0, SwapTotal: 10 * ki, SwapUsed: 0},
		},
		{name: "missing total", in: "MemFree: 1 kB\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseMemInfo(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestParseUptime(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    uint64
		wantErr bool
	}{
		{name: "normal", in: "350735.47 234388.90\n", want: 350735},
		{name: "empty", in: "", wantErr: true},
		{name: "negative", in: "-1 2\n", wantErr: true},
		{name: "nan", in: "NaN 2\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseUptime(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if got != tt.want {
				t.Errorf("got %d, want %d", got, tt.want)
			}
		})
	}
}

const netDevFixture = `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 1000      10    0    0    0     0          0         0     1000      10    0    0    0     0       0          0
  eth0: 5000      50    2    0    0     0          0         0     7000      70    3    0    0     0       0          0
vethabc: 10 1 0 0 0 0 0 0 20 2 0 0 0 0 0 0
  bad0: 1 2 3
`

func TestParseNetDev(t *testing.T) {
	tests := []struct {
		name    string
		in      string
		want    map[string]NetDev
		wantErr bool
	}{
		{
			name: "fixture",
			in:   netDevFixture,
			want: map[string]NetDev{
				"lo":      {RxBytes: 1000, TxBytes: 1000},
				"eth0":    {RxBytes: 5000, RxErrors: 2, TxBytes: 7000, TxErrors: 3},
				"vethabc": {RxBytes: 10, TxBytes: 20},
			},
		},
		{name: "header only", in: "Inter-| Receive\n face |bytes\n", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ParseNetDev(tt.in)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v", err, tt.wantErr)
			}
			if !tt.wantErr && !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestParseDiskStats(t *testing.T) {
	in := `   8       0 sda 100 0 2000 0 50 0 4000 0 0 0 0 0 0 0 0 0 0
   8       1 sda1 90 0 1800 0 40 0 3000 0 0 0 0
 259       0 nvme0n1 1 0 8 0 1 0 16 0 0 0 0
   7       0 loop0 1 0 2
`
	got, err := ParseDiskStats(in)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]DiskStat{
		"sda":     {SectorsRead: 2000, SectorsWritten: 4000},
		"sda1":    {SectorsRead: 1800, SectorsWritten: 3000},
		"nvme0n1": {SectorsRead: 8, SectorsWritten: 16},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}
}

func TestParseMounts(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []Mount
	}{
		{
			name: "basic and escapes",
			in: `/dev/sda1 / ext4 rw,relatime 0 0
proc /proc proc rw 0 0
/dev/sdb1 /mnt/my\040disk xfs rw 0 0
/dev/sdc1 /back\134slash ext4 rw 0 0
/dev/sdd1 /trailing\04 ext4 rw 0 0
short line
`,
			want: []Mount{
				{"/dev/sda1", "/", "ext4"},
				{"proc", "/proc", "proc"},
				{"/dev/sdb1", "/mnt/my disk", "xfs"},
				{"/dev/sdc1", `/back\slash`, "ext4"},
				{"/dev/sdd1", `/trailing\04`, "ext4"},
			},
		},
		{
			name: "long overlayfs line over 128 KiB",
			in: "overlay /var/lib/containerd/io.containerd.snapshotter.v1.overlayfs/snapshots/1/fs overlay rw,relatime,lowerdir=" +
				strings.Repeat("/layer/a:", 18000) + "/layer/base 0 0\n" +
				"/dev/sdb1 /data xfs rw,relatime 0 0\n",
			want: []Mount{
				{"overlay", "/var/lib/containerd/io.containerd.snapshotter.v1.overlayfs/snapshots/1/fs", "overlay"},
				{"/dev/sdb1", "/data", "xfs"},
			},
		},
		{
			name: "very long line over 1 MiB without trailing newline",
			in: "overlay /mnt/huge overlay rw,lowerdir=" +
				strings.Repeat("x", (1<<20)+(64<<10)) + " 0 0\n" +
				"/dev/sdc1 /after ext4 rw 0 0",
			want: []Mount{
				{"overlay", "/mnt/huge", "overlay"},
				{"/dev/sdc1", "/after", "ext4"},
			},
		},
		{
			name: "crlf endings",
			in:   "/dev/sda1 / ext4 rw 0 0\r\n/dev/sdb1 /data xfs rw 0 0\r\n",
			want: []Mount{
				{"/dev/sda1", "/", "ext4"},
				{"/dev/sdb1", "/data", "xfs"},
			},
		},
		{name: "empty", in: "", want: nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseMounts(tt.in)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %+v, want %+v", got, tt.want)
			}
		})
	}
}
