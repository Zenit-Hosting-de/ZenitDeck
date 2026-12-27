package pkgmgr

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

const (
	dpkgFmt = "-W -f ${Package}\t${Architecture}\t${db:Status-Abbrev}\t${Version}\n --"
	rpmFmt  = `-q --qf %{NAME}\t%{ARCH}\t%|EPOCH?{%{EPOCH}:}:{}|%{VERSION}-%{RELEASE}\n`
)

func TestStateInstalled(t *testing.T) {
	tests := []struct {
		name    string
		backend string
		progs   []string
		names   []string
		key     string
		resp    fakeResp
		want    map[string]string
		wantErr bool
	}{
		{
			name: "apt mixed", backend: NameAPT, progs: []string{"dpkg-query", "apt-get"},
			names: []string{"curl", "nginx", "gone", "libc6:i386", "held"},
			key:   "dpkg-query " + dpkgFmt + " curl nginx gone libc6:i386 held",
			resp: fakeResp{res: Result{ExitCode: 1, Stderr: "dpkg-query: no packages found matching nginx\n", Stdout: "" +
				"curl\tamd64\tii \t7.88.1-10+deb12u5\n" +
				"gone\tamd64\trc \t1.0-1\n" +
				"libc6\tamd64\tii \t2.36-9\n" +
				"held\tamd64\thi \t3.0-1\n"}},
			want: map[string]string{"curl": "7.88.1-10+deb12u5", "nginx": "", "gone": "", "libc6:i386": "", "held": "3.0-1"},
		},
		{
			name: "apt error", backend: NameAPT, progs: []string{"dpkg-query"},
			names: []string{"curl"}, key: "dpkg-query " + dpkgFmt + " curl",
			resp: fakeResp{res: Result{ExitCode: 2, Stderr: "dpkg-query: error: broken"}}, wantErr: true,
		},
		{
			name: "rpm mixed", backend: NameDNF, progs: []string{"rpm", "dnf"},
			names: []string{"kernel", "chrony.x86_64", "nginx"},
			key:   "rpm " + rpmFmt + " kernel chrony.x86_64 nginx",
			resp: fakeResp{res: Result{ExitCode: 1, Stdout: "" +
				"kernel\tx86_64\t5.14.0-362.8.1.el9_3\n" +
				"kernel\tx86_64\t5.14.0-427.13.1.el9_4\n" +
				"chrony\tx86_64\t4.5-1.el9\n" +
				"package nginx is not installed\n"}},
			want: map[string]string{"kernel": "5.14.0-427.13.1.el9_4", "chrony.x86_64": "4.5-1.el9", "nginx": ""},
		},
		{
			name: "rpm bad exit", backend: NameDNF, progs: []string{"rpm"},
			names: []string{"a"}, key: "rpm " + rpmFmt + " a",
			resp: fakeResp{res: Result{ExitCode: 5}}, wantErr: true,
		},
		{
			name: "pacman", backend: NamePacman, progs: []string{"pacman"},
			names: []string{"openssh", "nginx"}, key: "pacman -Q -- openssh nginx",
			resp: fakeResp{res: Result{ExitCode: 1, Stdout: "openssh 9.7p1-1\n", Stderr: "error: package 'nginx' was not found\n"}},
			want: map[string]string{"openssh": "9.7p1-1", "nginx": ""},
		},
		{
			name: "missing program", backend: NamePacman, progs: nil,
			names: []string{"x"}, key: "unused", wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newFakeRunner().on(tt.key, tt.resp)
			b, err := NewStateBackend(tt.backend, testSystem(t, r, tt.progs...), DefaultConfig())
			if err != nil {
				t.Fatal(err)
			}
			got, err := b.Installed(context.Background(), tt.names)
			if (err != nil) != tt.wantErr {
				t.Fatalf("err = %v, wantErr %v (calls %v)", err, tt.wantErr, r.keys())
			}
			if !tt.wantErr && !reflect.DeepEqual(got, tt.want) {
				t.Errorf("got %v, want %v", got, tt.want)
			}
		})
	}
}

func TestNewStateBackendUnknown(t *testing.T) {
	if _, err := NewStateBackend("zypper", &System{}, DefaultConfig()); err == nil {
		t.Error("want error")
	}
}

func TestValidateStateNames(t *testing.T) {
	tests := []struct {
		backend string
		names   []string
		ok      bool
	}{
		{NameAPT, []string{"libc6:amd64", "libc6:arm64", "curl", "libstdc++6", "g++", "g++-13", "clang++", "g++:amd64"}, true},
		{NameDNF, []string{"libc6:amd64"}, false},
		{NameDNF, []string{"NetworkManager", "perl-Net_SSLeay", "gcc-c++", "g++", "clang++", "libstdc++"}, true},
		{NamePacman, []string{"openssh", "g++", "clang++"}, true},
		{NameAPT, []string{"-oFoo"}, false},
		{NameAPT, []string{"-flag"}, false},
		{NameAPT, []string{"openssh-server-"}, false},
		{NameAPT, []string{"openssh-server+"}, false},
		{NameAPT, []string{"pkg-"}, false},
		{NameAPT, []string{"pkg+"}, false},
		{NameAPT, []string{"foo-"}, false},
		{NameAPT, []string{"foo+"}, false},
		{NameAPT, []string{"pkg+++"}, false},
		{NameAPT, []string{"pkg-++"}, false},
		{NameAPT, []string{"pkg.++"}, false},
		{NameAPT, []string{"pkg=1.0"}, false},
		{NameAPT, []string{"pkg/stable"}, false},
		{NameAPT, []string{"libc6:amd64-"}, false},
		{NameAPT, []string{"libc6:amd64+"}, false},
		{NameAPT, []string{"pkg+++:amd64"}, false},
		{NameAPT, []string{"NetworkManager"}, false},
		{NameAPT, []string{"perl-Net_SSLeay"}, false},
		{NameAPT, []string{"a", "a"}, false},
		{NameAPT, nil, false},
		{NameDNF, []string{"bash;rm"}, false},
		{NameDNF, []string{"pkg+++"}, false},
		{NamePacman, []string{"pkg-++"}, false},
	}
	for _, tt := range tests {
		if err := ValidateStateNames(tt.backend, tt.names); (err == nil) != tt.ok {
			t.Errorf("%s %v: err = %v", tt.backend, tt.names, err)
		}
	}

	// Direct StateBackend calls must also reject modifier injection.
	r := newFakeRunner()
	b, err := NewStateBackend(NameAPT, testSystem(t, r, "apt-get", "dpkg-query"), DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"openssh-server-", "openssh-server+", "pkg+", "foo-", "foo+", "pkg+++", "pkg-++", "pkg=1.0", "pkg/stable", "-flag"} {
		if _, err := b.Installed(context.Background(), []string{bad}); !errors.Is(err, ErrInvalidName) {
			t.Errorf("Installed(%q) = %v, want ErrInvalidName", bad, err)
		}
		if _, err := b.Install(context.Background(), []string{bad}, nil); !errors.Is(err, ErrInvalidName) {
			t.Errorf("Install(%q) = %v, want ErrInvalidName", bad, err)
		}
		if _, err := b.Remove(context.Background(), []string{bad}, nil); !errors.Is(err, ErrInvalidName) {
			t.Errorf("Remove(%q) = %v, want ErrInvalidName", bad, err)
		}
	}
	if len(r.calls) != 0 {
		t.Fatalf("invalid direct StateBackend calls executed commands: %v", r.keys())
	}
}

func TestEnsureState(t *testing.T) {
	aptOpts := "-y -q -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold -o Dpkg::Use-Pty=0 -o DPkg::Lock::Timeout=120"
	tests := []struct {
		name         string
		backend      string
		progs        []string
		install      []string
		remove       []string
		responses    map[string]fakeResp
		wantCalls    []string
		wantIsolated int
		upgraded     []string
		failed       []string
		exit         int
		wantErr      string
	}{
		{
			name: "apt install and remove", backend: NameAPT, progs: []string{"apt-get", "dpkg-query"},
			install: []string{"curl", "htop"}, remove: []string{"telnet"},
			responses: map[string]fakeResp{
				"apt-get " + aptOpts + " install -- curl htop": {res: Result{}, lines: []string{"Setting up htop"}},
				"apt-get " + aptOpts + " remove -- telnet":     {res: Result{}},
				"dpkg-query " + dpkgFmt + " curl htop telnet":  {res: Result{ExitCode: 0, Stdout: "curl\tamd64\tii \t8.0\nhtop\tamd64\tii \t3.2\ntelnet\tamd64\trc \t0.17\n"}},
			},
			wantCalls: []string{
				"apt-get " + aptOpts + " install -- curl htop",
				"apt-get " + aptOpts + " remove -- telnet",
				"dpkg-query " + dpkgFmt + " curl htop telnet",
			},
			wantIsolated: 2,
			upgraded:     []string{"curl", "htop", "telnet"},
		},
		{
			name: "apt install literal ++ packages", backend: NameAPT, progs: []string{"apt-get", "dpkg-query"},
			install: []string{"g++", "clang++"},
			responses: map[string]fakeResp{
				"apt-get " + aptOpts + " install -- g++ clang++": {res: Result{}, lines: []string{"Setting up htop"}},
				"dpkg-query " + dpkgFmt + " g++ clang++":         {res: Result{ExitCode: 0, Stdout: "g++\tamd64\tii \t4:12.2.0-3\nclang++\tamd64\tii \t1:14.0-55.7~deb12u1\n"}},
			},
			wantCalls: []string{
				"apt-get " + aptOpts + " install -- g++ clang++",
				"dpkg-query " + dpkgFmt + " g++ clang++",
			},
			wantIsolated: 1,
			upgraded:     []string{"clang++", "g++"},
		},
		{
			name: "dnf install fails, remove skipped", backend: NameDNF, progs: []string{"dnf", "rpm"},
			install: []string{"nope"}, remove: []string{"telnet"},
			responses: map[string]fakeResp{
				"dnf -y install nope":            {res: Result{ExitCode: 1, Stderr: "Error: Unable to find a match: nope"}},
				"rpm " + rpmFmt + " nope telnet": {res: Result{ExitCode: 1, Stdout: "package nope is not installed\ntelnet\tx86_64\t1:0.17-85.el9\n"}},
			},
			wantCalls:    []string{"dnf -y install nope", "rpm " + rpmFmt + " nope telnet"},
			wantIsolated: 1,
			failed:       []string{"nope", "telnet"},
			exit:         1,
			wantErr:      "Unable to find a match",
		},
		{
			name: "pacman install only", backend: NamePacman, progs: []string{"pacman"},
			install: []string{"chrony"},
			responses: map[string]fakeResp{
				"pacman -S --needed --noconfirm --noprogressbar -- chrony": {res: Result{}},
				"pacman -Q -- chrony": {res: Result{Stdout: "chrony 4.5-1\n"}},
			},
			wantCalls:    []string{"pacman -S --needed --noconfirm --noprogressbar -- chrony", "pacman -Q -- chrony"},
			wantIsolated: 1,
			upgraded:     []string{"chrony"},
		},
		{
			name: "pacman remove only, query fails", backend: NamePacman, progs: []string{"pacman"},
			remove: []string{"b", "a"},
			responses: map[string]fakeResp{
				"pacman -R --noconfirm --noprogressbar -- b a": {res: Result{}},
				"pacman -Q -- b a": {res: Result{ExitCode: 3}},
			},
			wantCalls:    []string{"pacman -R --noconfirm --noprogressbar -- b a", "pacman -Q -- b a"},
			wantIsolated: 1,
			failed:       []string{"a", "b"},
		},
		{name: "nothing", backend: NameAPT, wantErr: "nothing to install"},
		{name: "overlap", backend: NameAPT, install: []string{"curl"}, remove: []string{"curl:amd64"}, wantErr: "both"},
		{name: "invalid", backend: NameAPT, install: []string{"--purge"}, wantErr: "invalid package name"},
		{name: "arch qualifier on dnf", backend: NameDNF, remove: []string{"x:amd64"}, wantErr: "only supported by apt"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newFakeRunner()
			for k, v := range tt.responses {
				r.on(k, v)
			}
			b, err := NewStateBackend(tt.backend, testSystem(t, r, tt.progs...), DefaultConfig())
			if err != nil {
				t.Fatal(err)
			}
			var progress []string
			rep, err := EnsureState(context.Background(), b, tt.install, tt.remove, func(l string) { progress = append(progress, l) })
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want %q", err, tt.wantErr)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if tt.wantCalls == nil {
				if rep != nil || len(r.keys()) != 0 {
					t.Fatalf("validation errors must not run anything: %v", r.keys())
				}
				return
			}
			if !reflect.DeepEqual(r.keys(), tt.wantCalls) {
				t.Errorf("calls = %q\nwant    %q", r.keys(), tt.wantCalls)
			}
			iso := 0
			for _, c := range r.calls {
				if c.Isolate {
					iso++
				}
			}
			if iso != tt.wantIsolated {
				t.Errorf("isolated calls = %d, want %d", iso, tt.wantIsolated)
			}
			if !reflect.DeepEqual(rep.Upgraded, tt.upgraded) || !reflect.DeepEqual(rep.Failed, tt.failed) {
				t.Errorf("upgraded %v failed %v, want %v %v", rep.Upgraded, rep.Failed, tt.upgraded, tt.failed)
			}
			if rep.ExitCode != tt.exit {
				t.Errorf("exit = %d, want %d", rep.ExitCode, tt.exit)
			}
			if tt.backend == NameAPT && (len(progress) == 0 || !strings.Contains(rep.LogTail, "Setting up htop")) {
				t.Errorf("progress %v / tail %q", progress, rep.LogTail)
			}
		})
	}
}

func TestEnsureStateCanceled(t *testing.T) {
	r := newFakeRunner().on("pacman -S --needed --noconfirm --noprogressbar -- x", fakeResp{err: context.Canceled})
	b, _ := NewStateBackend(NamePacman, testSystem(t, r, "pacman"), DefaultConfig())
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rep, err := EnsureState(ctx, b, []string{"x"}, nil, nil)
	if !errors.Is(err, context.Canceled) || rep == nil || !reflect.DeepEqual(rep.Failed, []string{"x"}) {
		t.Errorf("rep %+v err %v", rep, err)
	}
}
