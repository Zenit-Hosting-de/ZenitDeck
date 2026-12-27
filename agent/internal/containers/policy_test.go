package containers

import (
	"errors"
	"strings"
	"testing"
)

func TestCheckComposePolicy(t *testing.T) {
	const dir = "/var/lib/zenitdeck/compose/web"
	const sock = "/var/run/docker.sock"
	def := Config{}.WithDefaults().ComposePolicy
	permissive := def
	permissive.AllowPrivileged = true
	permissive.AllowHostNetwork = true
	permissive.AllowHostNamespaces = true
	permissive.AllowDevices = true
	permissive.AllowBuild = true
	permissive.AllowedCapabilities = []string{"NET_ADMIN"}
	permissive.AllowedSecurityOpts = []string{"seccomp=unconfined"}
	permissive.AllowedBindRoots = []string{"/srv"}

	tests := []struct {
		name    string
		doc     string
		pol     ComposePolicy
		wantErr string // "" = allowed; substring of the error otherwise
	}{
		{"minimal", `{"services":{"web":{"image":"nginx:1.27","ports":["80:80"]}}}`, def, ""},
		{"named volume and relative bind", `{"services":{"db":{"image":"postgres","volumes":["data:/var/lib/postgresql/data","./init:/docker-entrypoint-initdb.d:ro"]}},"volumes":{"data":{}}}`, def, ""},
		{"anonymous volume", `{"services":{"a":{"image":"x","volumes":["/cache"]}}}`, def, ""},
		{"x- extension keys", `{"x-common":{"a":1},"services":{"a":{"image":"x","x-foo":true}}}`, def, ""},
		{"no-new-privileges", `{"services":{"a":{"image":"x","security_opt":["no-new-privileges:true"]}}}`, def, ""},
		{"privileged false", `{"services":{"a":{"image":"x","privileged":false}}}`, def, ""},
		{"env_file relative", `{"services":{"a":{"image":"x","env_file":[".env",{"path":"./.env","required":false}]}}}`, def, ""},
		{"extends same file", `{"services":{"base":{"image":"x"},"a":{"extends":{"service":"base"}}}}`, def, ""},
		{"secret file relative", `{"services":{"a":{"image":"x"}},"secrets":{"s":{"file":"./s.txt"}}}`, def, ""},

		{"privileged", `{"services":{"a":{"image":"x","privileged":true}}}`, def, "privileged is not allowed"},
		{"privileged string", `{"services":{"a":{"image":"x","privileged":"yes"}}}`, def, "privileged is not allowed"},
		{"privileged interpolated", `{"services":{"a":{"image":"x","privileged":"${P}"}}}`, def, "interpolation"},
		{"privileged hook", `{"services":{"a":{"image":"x","post_start":[{"command":"id","privileged":true}]}}}`, def, "privileged is not allowed"},
		{"host network", `{"services":{"a":{"image":"x","network_mode":"host"}}}`, def, "network_mode host"},
		{"host network external", `{"services":{"a":{"image":"x","networks":["h"]}},"networks":{"h":{"external":true,"name":"host"}}}`, def, "host network"},
		{"pid host", `{"services":{"a":{"image":"x","pid":"host"}}}`, def, "pid host"},
		{"userns host", `{"services":{"a":{"image":"x","userns_mode":"host"}}}`, def, "userns_mode host"},
		{"docker socket short", `{"services":{"a":{"image":"x","volumes":["/var/run/docker.sock:/var/run/docker.sock"]}}}`, def, "protected host path"},
		{"docker socket /run", `{"services":{"a":{"image":"x","volumes":["/run/docker.sock:/s"]}}}`, def, "protected host path"},
		{"docker socket long", `{"services":{"a":{"image":"x","volumes":[{"type":"bind","source":"/var/run/docker.sock","target":"/s"}]}}}`, def, "protected host path"},
		{"socket parent", `{"services":{"a":{"image":"x","volumes":["/var/run:/h"]}}}`, permissive, "protected host path"},
		{"host root", `{"services":{"a":{"image":"x","volumes":["/:/host"]}}}`, permissive, "protected host path"},
		{"etc child", `{"services":{"a":{"image":"x","volumes":["/etc/shadow:/s:ro"]}}}`, permissive, "protected host path"},
		{"socket even if root allowed", `{"services":{"a":{"image":"x","volumes":["/srv/../var/run/docker.sock:/s"]}}}`, permissive, "protected host path"},
		{"host bind outside roots", `{"services":{"a":{"image":"x","volumes":["/srv/data:/data"]}}}`, def, "outside the allowed bind roots"},
		{"home bind", `{"services":{"a":{"image":"x","volumes":["~/x:/x"]}}}`, def, "home-relative"},
		{"relative escape", `{"services":{"a":{"image":"x","volumes":["../other:/x"]}}}`, def, "leaves the project directory"},
		{"other project via compose root", `{"services":{"a":{"image":"x","volumes":["/var/lib/zenitdeck/compose:/x"]}}}`, permissive, "protected host path"},
		{"interpolated bind", `{"services":{"a":{"image":"x","volumes":["${HOME}:/x"]}}}`, def, "interpolation"},
		{"npipe", `{"services":{"a":{"image":"x","volumes":[{"type":"npipe","source":"x","target":"/x"}]}}}`, def, "volume type"},
		{"driver_opts bind", `{"services":{"a":{"image":"x"}},"volumes":{"v":{"driver_opts":{"type":"none","o":"bind","device":"/etc"}}}}`, def, "protected host path"},
		{"volumes_from project service", `{"services":{"data":{"image":"x","volumes":["d:/d"]},"a":{"image":"x","volumes_from":["data","data:ro"]}},"volumes":{"d":{}}}`, def, ""},
		{"volumes_from foreign container", `{"services":{"x":{"image":"alpine","volumes_from":["container:watchtower"],"command":["sleep","inf"]}}}`, def, "outside the project"},
		{"volumes_from foreign container ro", `{"services":{"x":{"image":"alpine","volumes_from":["container:watchtower:ro"]}}}`, def, "outside the project"},
		{"volumes_from unknown service", `{"services":{"x":{"image":"alpine","volumes_from":["watchtower"]}}}`, def, "does not name a service"},
		{"volumes_from not a list", `{"services":{"x":{"image":"alpine","volumes_from":"container:w"}}}`, def, "must be a list"},
		{"volumes_from interpolated", `{"services":{"x":{"image":"alpine","volumes_from":["${C}"]}}}`, def, "interpolation"},
		{"volumes_from container privileged override", `{"services":{"x":{"image":"alpine","volumes_from":["container:w"]}}}`, permissive, ""},
		{"pid container", `{"services":{"a":{"image":"x","pid":"container:watchtower"}}}`, def, "joins a container outside the project"},
		{"ipc container", `{"services":{"a":{"image":"x","ipc":"container:w"}}}`, def, "joins a container outside the project"},
		{"network_mode container", `{"services":{"a":{"image":"x","network_mode":"container:w"}}}`, def, "joins a container outside the project"},
		{"network_mode project service", `{"services":{"vpn":{"image":"x"},"a":{"image":"x","network_mode":"service:vpn"}}}`, def, ""},
		{"network_mode unknown service", `{"services":{"a":{"image":"x","network_mode":"service:vpn"}}}`, def, "does not name a service"},
		{"pid container permissive", `{"services":{"a":{"image":"x","pid":"container:w","network_mode":"container:w"}}}`, permissive, ""},
		{"driver_opts relative bind device", `{"services":{"x":{"image":"alpine","volumes":["h:/h"]}},"volumes":{"h":{"driver":"local","driver_opts":{"type":"none","o":"bind","device":"etc"}}}}`, def, "must be an absolute host path"},
		{"driver_opts relative device run", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"o":"rbind,ro","device":"run"}}}}`, permissive, "must be an absolute host path"},
		{"driver_opts relative block device", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"ext4","device":"dev/sda1"}}}}`, permissive, `filesystem type "ext4" is not allowed`},
		{"driver_opts bind allowed root", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"none","o":"bind","device":"/srv/data"}}}}`, permissive, ""},
		{"driver_opts nfs", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"nfs","o":"addr=10.0.0.1,rw","device":":/export/data"}}}}`, def, ""},
		{"driver_opts tmpfs", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"tmpfs","o":"size=100m","device":"tmpfs"}}}}`, def, ""},
		{"driver_opts nfs with bind option", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"nfs","o":"bind","device":"etc"}}}}`, def, "must be an absolute host path"},

		// driver_opts bypasses without device or via unsafe type/o/driver
		{"driver_opts overlay no device", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver":"local","driver_opts":{"type":"overlay"}}}}`, permissive, `filesystem type "overlay" is not allowed`},
		{"driver_opts overlay dirs no device", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"overlay","o":"lowerdir=/etc,upperdir=/tmp/u,workdir=/tmp/w"}}}}`, permissive, `filesystem type "overlay" is not allowed`},
		{"driver_opts proc no device", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"proc"}}}}`, permissive, `filesystem type "proc" is not allowed`},
		{"driver_opts sysfs no device", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"sysfs"}}}}`, permissive, `filesystem type "sysfs" is not allowed`},
		{"driver_opts devtmpfs no device", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"devtmpfs"}}}}`, permissive, `filesystem type "devtmpfs" is not allowed`},
		{"driver_opts debugfs no device", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"debugfs"}}}}`, permissive, `filesystem type "debugfs" is not allowed`},
		{"driver_opts tracefs no device", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"tracefs"}}}}`, permissive, `filesystem type "tracefs" is not allowed`},
		{"driver_opts cgroup no device", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"cgroup"}}}}`, permissive, `filesystem type "cgroup" is not allowed`},
		{"driver_opts cgroup2 no device", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"cgroup2"}}}}`, permissive, `filesystem type "cgroup2" is not allowed`},
		{"driver_opts securityfs no device", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"securityfs"}}}}`, permissive, `filesystem type "securityfs" is not allowed`},
		{"driver_opts unknown fs type", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"btrfs"}}}}`, permissive, `filesystem type "btrfs" is not allowed`},
		{"driver_opts case variant duplicate key", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"tmpfs","Type":"proc"}}}}`, def, "duplicate option"},
		{"driver_opts uppercase Type", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"Type":"proc"}}}}`, def, `filesystem type "proc" is not allowed`},
		{"driver_opts non-scalar o", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"o":["lowerdir=/etc"]}}}}`, def, "must be a scalar"},
		{"driver_opts bind without device", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"none","o":"bind"}}}}`, permissive, "bind mount requires an explicit absolute host path"},
		{"driver_opts rbind without device", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"o":"rbind,ro"}}}}`, permissive, "bind mount requires an explicit absolute host path"},
		{"driver_opts o lowerdir no type", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"o":"lowerdir=/etc,upperdir=/tmp/u,workdir=/tmp/w"}}}}`, permissive, `option "lowerdir" is not allowed`},
		{"driver_opts o lowerdir+", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"o":"lowerdir+=/etc"}}}}`, permissive, `option "lowerdir+" is not allowed`},
		{"driver_opts o upperdir", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"o":"upperdir=/tmp/u"}}}}`, permissive, `option "upperdir" is not allowed`},
		{"driver_opts o workdir", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"o":"workdir=/tmp/w"}}}}`, permissive, `option "workdir" is not allowed`},
		{"driver_opts o datadir", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"o":"datadir+=/etc"}}}}`, permissive, `option "datadir+" is not allowed`},
		{"driver_opts o device", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"o":"bind,device=/etc"}}}}`, permissive, `option "device" is not allowed`},
		{"driver_opts o source", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"o":"source=/etc"}}}}`, permissive, `option "source" is not allowed`},
		{"driver_opts o credentials", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"cifs","o":"credentials=/etc/shadow","device":"10.0.0.1:/share"}}}}`, permissive, `option "credentials" is not allowed`},
		{"driver_opts o cred", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"cifs","o":"cred=/etc/shadow","device":"10.0.0.1:/share"}}}}`, permissive, `option "cred" is not allowed`},
		{"driver_opts o newline", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"o":"ro\nlowerdir=/etc"}}}}`, def, "newlines"},
		{"driver_opts non-local driver device path", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver":"custom","driver_opts":{"device":"/etc"}}}}`, permissive, "protected host path"},
		{"driver_opts non-local driver relative device path", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver":"custom","driver_opts":{"device":"dir/../../etc"}}}}`, def, "leaves the project directory"},
		{"driver_opts non-local driver o lowerdir", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver":"custom","driver_opts":{"o":"lowerdir=/etc"}}}}`, permissive, `option "lowerdir" is not allowed`},
		{"driver_opts non-local driver remote uri", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver":"rclone","driver_opts":{"device":"s3://bucket/path"}}}}`, def, ""},
		{"driver_opts tmpfs colon path", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"tmpfs","device":":/etc"}}}}`, def, "must be an absolute host path"},
		{"driver_opts nfs relative device path", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"nfs","device":"dir/../../etc"}}}}`, def, "must be an absolute host path"},
		{"driver_opts driver interpolation", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver":"${DRV}","driver_opts":{"o":"ro"}}}}`, def, "interpolation"},
		{"driver_opts non-object", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":["o=bind"]}}}`, def, "must be an object"},

		// relative path-like volume sources containing "/"
		{"relative nested escape short", `{"services":{"a":{"image":"x","volumes":["dir/../../etc:/x"]}}}`, def, "leaves the project directory"},
		{"relative nested escape long untyped", `{"services":{"a":{"image":"x","volumes":[{"source":"dir/../../etc","target":"/x"}]}}}`, def, "leaves the project directory"},
		{"relative path with volume type", `{"services":{"a":{"image":"x","volumes":[{"type":"volume","source":"dir/../../etc","target":"/x"}]}}}`, def, "must be a volume name"},
		{"relative nested in project short", `{"services":{"a":{"image":"x","volumes":["dir/sub:/x"]}}}`, def, ""},
		{"image volume allows slash", `{"services":{"a":{"image":"x","volumes":[{"type":"image","source":"ghcr.io/org/app:1","target":"/app"}]}}}`, def, ""},

		// Podman ns: and unknown namespace schemes
		{"pid ns denied", `{"services":{"a":{"image":"x","pid":"ns:/proc/1/ns/pid"}}}`, def, "host namespace path"},
		{"network_mode ns denied", `{"services":{"a":{"image":"x","network_mode":"ns:/proc/1/ns/net"}}}`, def, "host namespace path"},
		{"ipc NS uppercase denied", `{"services":{"a":{"image":"x","ipc":"NS:/proc/1/ns/ipc"}}}`, def, "host namespace path"},
		{"pid ns permissive", `{"services":{"a":{"image":"x","pid":"ns:/proc/1/ns/pid","network_mode":"ns:/proc/1/ns/net"}}}`, permissive, ""},
		{"pid unknown scheme", `{"services":{"a":{"image":"x","pid":"file:/proc/1/ns/pid"}}}`, permissive, "unsupported namespace scheme"},
		{"network_mode unknown scheme", `{"services":{"a":{"image":"x","network_mode":"slirp4netns:allow_host_loopback=true"}}}`, permissive, "unsupported namespace scheme"},
		{"valid namespace modes", `{"services":{"a":{"image":"x","network_mode":"slirp4netns","pid":"private","ipc":"shareable","uts":"private"}}}`, def, ""},
		{"network_mode pasta", `{"services":{"a":{"image":"x","network_mode":"pasta"}}}`, def, ""},
		{"network_mode bridge and none", `{"services":{"a":{"image":"x","network_mode":"bridge"},"b":{"image":"x","network_mode":"none"}}}`, def, ""},
		{"network_mode non-string", `{"services":{"a":{"image":"x","network_mode":["host"]}}}`, def, "must be a string"},
		{"pid non-string", `{"services":{"a":{"image":"x","pid":["${P}"]}}}`, def, "interpolation"},
		{"host network external key without name", `{"services":{"a":{"image":"x","networks":["host"]}},"networks":{"host":{"external":true}}}`, def, "host network"},
		{"host network external map name", `{"services":{"a":{"image":"x","networks":["h"]}},"networks":{"h":{"external":{"name":"host"}}}}`, def, "host network"},
		{"host network uppercase", `{"services":{"a":{"image":"x","network_mode":"Host"}}}`, def, "network_mode host"},
		{"non-external network named host allowed", `{"services":{"a":{"image":"x","networks":["host"]}},"networks":{"host":{}}}`, def, ""},
		{"cap_add", `{"services":{"a":{"image":"x","cap_add":["SYS_ADMIN"]}}}`, def, "cap_add"},
		{"cap_add ALL", `{"services":{"a":{"image":"x","cap_add":["ALL"]}}}`, permissive, "cap_add"},
		{"devices", `{"services":{"a":{"image":"x","devices":["/dev/sda:/dev/sda"]}}}`, def, "devices is not allowed"},
		{"gpu reservation", `{"services":{"a":{"image":"x","deploy":{"resources":{"reservations":{"devices":[{"capabilities":["gpu"]}]}}}}}}`, def, "reservations.devices"},
		{"security_opt unconfined", `{"services":{"a":{"image":"x","security_opt":["seccomp=unconfined"]}}}`, def, "security_opt"},
		{"build", `{"services":{"a":{"build":"."}}}`, def, "build is not allowed"},
		{"extends file", `{"services":{"a":{"extends":{"file":"/etc/x.yml","service":"b"}}}}`, def, "extends.file"},
		{"include", `{"include":["/etc/compose.yml"],"services":{}}`, def, `top-level key "include"`},
		{"provider", `{"services":{"a":{"provider":{"type":"evil"}}}}`, def, `key "provider"`},
		{"use_api_socket", `{"services":{"a":{"image":"x","use_api_socket":true}}}`, def, `key "use_api_socket"`},
		{"env_file absolute", `{"services":{"a":{"image":"x","env_file":"/root/.ssh/id_rsa"}}}`, def, "inside the project directory"},
		{"label_file escape", `{"services":{"a":{"image":"x","label_file":"../../x"}}}`, def, "inside the project directory"},
		{"secret file absolute", `{"services":{"a":{"image":"x"}},"secrets":{"s":{"file":"/etc/shadow"}}}`, def, "inside the project directory"},
		{"config file escape", `{"services":{"a":{"image":"x"}},"configs":{"c":{"file":"../x"}}}`, def, "inside the project directory"},

		{"permissive allows", `{"services":{"a":{"image":"x","privileged":true,"network_mode":"host","pid":"host","cap_add":["CAP_NET_ADMIN"],"devices":["/dev/fuse"],"security_opt":["seccomp=unconfined"],"volumes":["/srv/data:/data"],"build":"./ctx"}}}`, permissive, ""},
		{"build context escape", `{"services":{"a":{"build":{"context":"/"}}}}`, permissive, "build context"},
		{"build privileged denied", `{"services":{"a":{"build":{"context":".","privileged":true}}}}`, ComposePolicy{AllowBuild: true, DeniedHostPaths: def.DeniedHostPaths}, "privileged is not allowed"},
		{"build privileged interpolated", `{"services":{"a":{"build":{"context":".","privileged":"${P}"}}}}`, permissive, "interpolation"},
		{"build secrets denied", `{"services":{"a":{"build":{"context":".","secrets":["s"]}}}}`, permissive, "build.secrets is not allowed"},
		{"build ssh denied", `{"services":{"a":{"build":{"context":".","ssh":["default"]}}}}`, permissive, "build.ssh is not allowed"},
		{"build entitlements denied", `{"services":{"a":{"build":{"context":".","entitlements":["security.insecure"]}}}}`, permissive, "build.entitlements is not allowed"},
		{"build network host denied", `{"services":{"a":{"build":{"context":".","network":"host"}}}}`, ComposePolicy{AllowBuild: true, DeniedHostPaths: def.DeniedHostPaths}, "build.network host is not allowed"},
		{"build network ns denied", `{"services":{"a":{"build":{"context":".","network":"ns:/proc/1/ns/net"}}}}`, ComposePolicy{AllowBuild: true, DeniedHostPaths: def.DeniedHostPaths}, "host namespace path"},
		{"build network container denied", `{"services":{"a":{"build":{"context":".","network":"container:w"}}}}`, ComposePolicy{AllowBuild: true, DeniedHostPaths: def.DeniedHostPaths}, "outside the project"},
		{"build network none allowed", `{"services":{"a":{"build":{"context":".","network":"none"}}}}`, ComposePolicy{AllowBuild: true, DeniedHostPaths: def.DeniedHostPaths}, ""},
		{"build network host permissive", `{"services":{"a":{"build":{"context":".","network":"host"}}}}`, permissive, ""},
		{"build dockerfile escape", `{"services":{"a":{"build":{"context":"./ctx","dockerfile":"../../etc/passwd"}}}}`, permissive, "build dockerfile"},
		{"build dockerfile absolute", `{"services":{"a":{"build":{"context":".","dockerfile":"/etc/Dockerfile"}}}}`, permissive, "build dockerfile"},
		{"build dockerfile interpolated", `{"services":{"a":{"build":{"context":".","dockerfile":"${DF}"}}}}`, permissive, "interpolation"},
		{"build dockerfile relative allowed", `{"services":{"a":{"build":{"context":"./ctx","dockerfile":"Dockerfile"}}}}`, permissive, ""},
		{"cap_add interpolated", `{"services":{"a":{"image":"x","cap_add":["${CAP}"]}}}`, permissive, "interpolation"},
		{"cap_add non-string", `{"services":{"a":{"image":"x","cap_add":[123]}}}`, permissive, "must be strings"},
		{"security_opt interpolated", `{"services":{"a":{"image":"x","security_opt":["${OPT}"]}}}`, ComposePolicy{AllowedSecurityOpts: []string{"${OPT}"}}, "interpolation"},
		{"security_opt non-string", `{"services":{"a":{"image":"x","security_opt":[true]}}}`, def, "must be strings"},

		{"yaml not accepted", "services:\n  a:\n    image: x\n", def, "must be JSON"},
		{"duplicate key", `{"services":{"a":{"image":"x","privileged":false,"privileged":true}}}`, def, "duplicate key"},
		{"trailing data", `{"services":{}} {}`, def, "trailing data"},
		{"tab", "{\"services\":\t{}}", def, "tab"},
		{"not object", `[1]`, def, "must be an object"},
		{"empty", ``, def, "empty"},
		{"services missing", `{"name":"x"}`, def, "services must be an object"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := CheckComposePolicy([]byte(tt.doc), tt.pol, dir, sock)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestPolicyErrorListsAllViolations(t *testing.T) {
	err := CheckComposePolicy([]byte(`{"services":{"a":{"image":"x","privileged":true,"pid":"host","volumes":["/var/run/docker.sock:/s"]}}}`),
		Config{}.WithDefaults().ComposePolicy, "/c/p", "/var/run/docker.sock")
	var pe *PolicyError
	if !errors.As(err, &pe) || len(pe.Violations) != 3 {
		t.Fatalf("err = %v, want 3 violations", err)
	}
}

func TestDecodeStrictJSONDepth(t *testing.T) {
	doc := strings.Repeat("[", 100) + strings.Repeat("]", 100)
	if _, err := decodeStrictJSON([]byte(doc)); err == nil || !strings.Contains(err.Error(), "deeply") {
		t.Fatalf("err = %v", err)
	}
}
