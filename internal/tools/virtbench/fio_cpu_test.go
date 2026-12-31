package virtbench

import (
	"slices"
	"strings"
	"testing"
)

func TestReadFIOCPUConfig(t *testing.T) {
	for _, tc := range []struct {
		name     string
		manifest string
		want     fioCPUConfig
		wantErr  string
	}{
		{
			name: "cores and request",
			manifest: `apiVersion: kubevirt.io/v1
kind: VirtualMachine
metadata:
  name: fio-vm
spec:
  template:
    spec:
      domain:
        cpu:
          cores: 2
        resources:
          requests:
            cpu: "1"
`,
			want: fioCPUConfig{vcpus: 2, cpuRequest: "1"},
		},
		{
			name: "cores only",
			manifest: `apiVersion: kubevirt.io/v1
kind: VirtualMachine
metadata:
  name: fio-vm
spec:
  template:
    spec:
      domain:
        cpu:
          cores: 3
`,
			want: fioCPUConfig{vcpus: 3},
		},
		{
			name: "sockets cores threads multiply",
			manifest: `apiVersion: kubevirt.io/v1
kind: VirtualMachine
metadata:
  name: fio-vm
spec:
  template:
    spec:
      domain:
        cpu:
          sockets: 2
          cores: 2
          threads: 1
`,
			want: fioCPUConfig{vcpus: 4},
		},
		{
			name: "no cpu section",
			manifest: `apiVersion: kubevirt.io/v1
kind: VirtualMachine
metadata:
  name: fio-vm
spec:
  template:
    spec:
      domain:
        resources:
          requests:
            cpu: "1"
`,
			want: fioCPUConfig{},
		},
		{
			name: "cpu section without sizing fields",
			manifest: `apiVersion: kubevirt.io/v1
kind: VirtualMachine
metadata:
  name: fio-vm
spec:
  template:
    spec:
      domain:
        cpu:
          dedicatedIOThread: true
`,
			want: fioCPUConfig{},
		},
		{
			name: "numeric request",
			manifest: `apiVersion: kubevirt.io/v1
kind: VirtualMachine
metadata:
  name: fio-vm
spec:
  template:
    spec:
      domain:
        cpu:
          cores: 2
        resources:
          requests:
            cpu: 1
`,
			want: fioCPUConfig{vcpus: 2, cpuRequest: "1"},
		},
		{
			name: "instancetype",
			manifest: `apiVersion: kubevirt.io/v1
kind: VirtualMachine
metadata:
  name: fio-vm
spec:
  instancetype:
    name: small
  template:
    spec:
      domain:
        cpu:
          cores: 2
`,
			want: fioCPUConfig{instancetype: true},
		},
		{
			name: "negative cores",
			manifest: `apiVersion: kubevirt.io/v1
kind: VirtualMachine
metadata:
  name: fio-vm
spec:
  template:
    spec:
      domain:
        cpu:
          cores: -1
`,
			wantErr: "cpu.cores must be >= 1",
		},
		{
			name: "string cores",
			manifest: `apiVersion: kubevirt.io/v1
kind: VirtualMachine
metadata:
  name: fio-vm
spec:
  template:
    spec:
      domain:
        cpu:
          cores: "2"
`,
			wantErr: "cpu.cores must be",
		},
		{
			name: "boolean request",
			manifest: `apiVersion: kubevirt.io/v1
kind: VirtualMachine
metadata:
  name: fio-vm
spec:
  template:
    spec:
      domain:
        cpu:
          cores: 2
        resources:
          requests:
            cpu: true
`,
			wantErr: "not a CPU quantity",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := readFIOCPUConfig([]byte(tc.manifest))
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error = %v; want containing %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestFIOCPUArgs(t *testing.T) {
	const sized = `apiVersion: kubevirt.io/v1
kind: VirtualMachine
metadata:
  name: fio-vm
spec:
  template:
    spec:
      domain:
        cpu:
          cores: 3
        resources:
          requests:
            cpu: 1500m
`
	const unsized = `apiVersion: kubevirt.io/v1
kind: VirtualMachine
metadata:
  name: fio-vm
spec:
  template:
    spec:
      domain: {}
`
	const instancetyped = `apiVersion: kubevirt.io/v1
kind: VirtualMachine
metadata:
  name: fio-vm
spec:
  instancetype:
    name: small
  template:
    spec:
      domain: {}
`
	for _, tc := range []struct {
		name        string
		manifest    string
		args        []string
		wantFlags   []string
		wantWarning string
	}{
		{
			name:      "template cpu config",
			manifest:  sized,
			args:      []string{"fio", "--action", "run-all"},
			wantFlags: []string{"--vm-cpus", "3", "--vm-cpu-request", "1500m"},
		},
		{
			name:        "no cpu config falls back to virtbench default",
			manifest:    unsized,
			args:        []string{"fio", "--action", "run-all"},
			wantWarning: "no CPU configuration",
		},
		{
			name:     "instancetype keeps its size",
			manifest: instancetyped,
			args:     []string{"fio", "--action", "run-all"},
		},
		{
			name:     "explicit vm-cpus wins",
			manifest: sized,
			args:     []string{"fio", "--vm-cpus", "8"},
		},
		{
			name:     "explicit vm-cpu-request wins",
			manifest: sized,
			args:     []string{"fio", "--vm-cpu-request", "2"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			flags, warning, err := fioCPUArgs([]byte(tc.manifest), tc.args)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(flags, tc.wantFlags) {
				t.Errorf("flags = %v, want %v", flags, tc.wantFlags)
			}
			if tc.wantWarning != "" && !strings.Contains(warning, tc.wantWarning) {
				t.Errorf("warning = %q, want containing %q", warning, tc.wantWarning)
			}
			if tc.wantWarning == "" && warning != "" {
				t.Errorf("unexpected warning %q", warning)
			}
		})
	}
}
