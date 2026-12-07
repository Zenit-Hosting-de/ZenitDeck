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
		{"driver_opts relative block device", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"ext4","device":"dev/sda1"}}}}`, permissive, "must be an absolute host path"},
		{"driver_opts bind allowed root", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"none","o":"bind","device":"/srv/data"}}}}`, permissive, ""},
		{"driver_opts nfs", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"nfs","o":"addr=10.0.0.1,rw","device":":/export/data"}}}}`, def, ""},
		{"driver_opts tmpfs", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"tmpfs","o":"size=100m","device":"tmpfs"}}}}`, def, ""},
		{"driver_opts nfs with bind option", `{"services":{"x":{"image":"alpine"}},"volumes":{"h":{"driver_opts":{"type":"nfs","o":"bind","device":"etc"}}}}`, def, "must be an absolute host path"},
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
