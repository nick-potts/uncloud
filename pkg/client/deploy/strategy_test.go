package deploy

import (
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/psviderski/uncloud/api/pb"
	"github.com/psviderski/uncloud/pkg/api"
	"github.com/psviderski/uncloud/pkg/client/deploy/scheduler"
	"github.com/psviderski/uncloud/pkg/client/operation"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDetermineUpdateOrder(t *testing.T) {
	tests := []struct {
		name         string
		oldContainer api.ServiceContainer
		spec         api.ServiceSpec
		expected     string
	}{
		{
			name: "explicit stop-first order",
			oldContainer: api.ServiceContainer{
				Container: api.Container{
					InspectResponse: container.InspectResponse{
						Config: &container.Config{Labels: map[string]string{}},
					},
				},
			},
			spec: api.ServiceSpec{
				UpdateConfig: api.UpdateConfig{
					Order: api.UpdateOrderStopFirst,
				},
			},
			expected: api.UpdateOrderStopFirst,
		},
		{
			name: "explicit start-first order",
			oldContainer: api.ServiceContainer{
				Container: api.Container{
					InspectResponse: container.InspectResponse{
						Config: &container.Config{Labels: map[string]string{}},
					},
				},
			},
			spec: api.ServiceSpec{
				UpdateConfig: api.UpdateConfig{
					Order: api.UpdateOrderStartFirst,
				},
			},
			expected: api.UpdateOrderStartFirst,
		},
		{
			name: "explicit start-first overrides volume default",
			oldContainer: api.ServiceContainer{
				Container: api.Container{
					InspectResponse: container.InspectResponse{
						Config: &container.Config{Labels: map[string]string{}},
					},
				},
			},
			spec: api.ServiceSpec{
				UpdateConfig: api.UpdateConfig{
					Order: api.UpdateOrderStartFirst,
				},
				Volumes: []api.VolumeSpec{
					{
						Name: "data",
						Type: api.VolumeTypeVolume,
						VolumeOptions: &api.VolumeOptions{
							Name: "data",
						},
					},
				},
				Container: api.ContainerSpec{
					VolumeMounts: []api.VolumeMount{
						{
							VolumeName:    "data",
							ContainerPath: "/data",
						},
					},
				},
			},
			expected: api.UpdateOrderStartFirst,
		},
		{
			name: "single-replica service with volume defaults to stop-first",
			oldContainer: api.ServiceContainer{
				Container: api.Container{
					InspectResponse: container.InspectResponse{
						Config: &container.Config{Labels: map[string]string{}},
					},
				},
			},
			spec: api.ServiceSpec{
				Replicas: 1,
				Volumes: []api.VolumeSpec{
					{
						Name: "db-data",
						Type: api.VolumeTypeVolume,
						VolumeOptions: &api.VolumeOptions{
							Name: "db-data",
						},
					},
				},
				Container: api.ContainerSpec{
					VolumeMounts: []api.VolumeMount{
						{
							VolumeName:    "db-data",
							ContainerPath: "/var/lib/postgresql/data",
						},
					},
				},
			},
			expected: api.UpdateOrderStopFirst,
		},
		{
			name: "multi-replica service with volume defaults to start-first",
			oldContainer: api.ServiceContainer{
				Container: api.Container{
					InspectResponse: container.InspectResponse{
						Config: &container.Config{Labels: map[string]string{}},
					},
				},
			},
			spec: api.ServiceSpec{
				Replicas: 3,
				Volumes: []api.VolumeSpec{
					{
						Name: "app-data",
						Type: api.VolumeTypeVolume,
						VolumeOptions: &api.VolumeOptions{
							Name: "app-data",
						},
					},
				},
				Container: api.ContainerSpec{
					VolumeMounts: []api.VolumeMount{
						{
							VolumeName:    "app-data",
							ContainerPath: "/data",
						},
					},
				},
			},
			expected: api.UpdateOrderStartFirst,
		},
		{
			name: "service with bind mount defaults to start-first",
			oldContainer: api.ServiceContainer{
				Container: api.Container{
					InspectResponse: container.InspectResponse{
						Config: &container.Config{Labels: map[string]string{}},
					},
				},
			},
			spec: api.ServiceSpec{
				Volumes: []api.VolumeSpec{
					{
						Name: "config",
						Type: api.VolumeTypeBind,
						BindOptions: &api.BindOptions{
							HostPath: "/etc/app/config",
						},
					},
				},
				Container: api.ContainerSpec{
					VolumeMounts: []api.VolumeMount{
						{
							VolumeName:    "config",
							ContainerPath: "/config",
						},
					},
				},
			},
			expected: api.UpdateOrderStartFirst,
		},
		{
			name: "service with tmpfs mount defaults to start-first",
			oldContainer: api.ServiceContainer{
				Container: api.Container{
					InspectResponse: container.InspectResponse{
						Config: &container.Config{Labels: map[string]string{}},
					},
				},
			},
			spec: api.ServiceSpec{
				Volumes: []api.VolumeSpec{
					{
						Name: "tmp",
						Type: api.VolumeTypeTmpfs,
					},
				},
				Container: api.ContainerSpec{
					VolumeMounts: []api.VolumeMount{
						{
							VolumeName:    "tmp",
							ContainerPath: "/tmp",
						},
					},
				},
			},
			expected: api.UpdateOrderStartFirst,
		},
		{
			name: "stateless service defaults to start-first",
			oldContainer: api.ServiceContainer{
				Container: api.Container{
					InspectResponse: container.InspectResponse{
						Config: &container.Config{Labels: map[string]string{}},
					},
				},
			},
			spec: api.ServiceSpec{
				Container: api.ContainerSpec{
					Image: "nginx:latest",
				},
			},
			expected: api.UpdateOrderStartFirst,
		},
		{
			name: "port conflict forces stop-first",
			oldContainer: api.ServiceContainer{
				Container: api.Container{
					InspectResponse: container.InspectResponse{
						Config: &container.Config{
							Labels: map[string]string{
								api.LabelServicePorts: `[{"container_port":8080,"published_port":8080,"protocol":"tcp","mode":"host"}]`,
							},
						},
					},
				},
			},
			spec: api.ServiceSpec{
				Ports: []api.PortSpec{
					{
						ContainerPort: 8080,
						PublishedPort: 8080,
						Protocol:      "tcp",
						Mode:          api.PortModeHost,
					},
				},
			},
			expected: api.UpdateOrderStopFirst,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := determineUpdateOrder(tt.oldContainer, tt.spec)
			assert.Equal(t, tt.expected, result)
		})
	}
}

func TestReconcileGlobalContainer(t *testing.T) {
	container1 := api.ServiceContainer{
		Container: api.Container{
			InspectResponse: container.InspectResponse{
				ContainerJSONBase: &container.ContainerJSONBase{
					ID:    "container-1",
					State: &container.State{Running: true},
				},
				Config: &container.Config{
					Labels: map[string]string{
						api.LabelServicePorts: "8080:8080/tcp@host",
					},
				},
			},
		},
	}
	container2WithPort9090 := api.ServiceContainer{
		Container: api.Container{
			InspectResponse: container.InspectResponse{
				ContainerJSONBase: &container.ContainerJSONBase{
					ID:    "container-2",
					State: &container.State{Running: true},
				},
				Config: &container.Config{
					Labels: map[string]string{
						api.LabelServicePorts: "9090:9090/tcp@host",
					},
				},
			},
		},
	}
	container2WithPort3000 := api.ServiceContainer{
		Container: api.Container{
			InspectResponse: container.InspectResponse{
				ContainerJSONBase: &container.ContainerJSONBase{
					ID:    "container-2",
					State: &container.State{Running: true},
				},
				Config: &container.Config{
					Labels: map[string]string{
						api.LabelServicePorts: "3000:3000/tcp@host",
					},
				},
			},
		},
	}

	tests := []struct {
		name          string
		containers    []api.ServiceContainer
		spec          api.ServiceSpec
		forceRecreate bool
		expectedOps   []operation.Operation
	}{
		{
			name:       "no containers creates new",
			containers: nil,
			spec: api.ServiceSpec{
				Container: api.ContainerSpec{Image: "nginx:latest"},
			},
			expectedOps: []operation.Operation{
				&operation.RunContainerOperation{
					ServiceID:   "service-1",
					MachineID:   "machine-1",
					MachineName: "machine-1",
				},
			},
		},
		{
			name: "single running container with port conflict uses replace",
			containers: []api.ServiceContainer{
				container1,
			},
			spec: api.ServiceSpec{
				Container: api.ContainerSpec{Image: "nginx:latest"},
				Ports: []api.PortSpec{
					{ContainerPort: 8080, PublishedPort: 8080, Protocol: "tcp", Mode: api.PortModeHost},
				},
			},
			expectedOps: []operation.Operation{
				&operation.RunContainerOperation{
					ServiceID:   "service-1",
					MachineID:   "machine-1",
					MachineName: "machine-1",
					Replaces:    &container1,
					Order:       api.UpdateOrderStopFirst,
				},
			},
		},
		{
			name: "multiple running containers with different conflicting ports stops extras before replace",
			containers: []api.ServiceContainer{
				container1,
				container2WithPort9090,
			},
			spec: api.ServiceSpec{
				Container: api.ContainerSpec{Image: "nginx:latest"},
				Ports: []api.PortSpec{
					{ContainerPort: 8080, PublishedPort: 8080, Protocol: "tcp", Mode: api.PortModeHost},
					{ContainerPort: 9090, PublishedPort: 9090, Protocol: "tcp", Mode: api.PortModeHost},
				},
			},
			expectedOps: []operation.Operation{
				&operation.StopContainerOperation{
					ServiceName: container2WithPort9090.ServiceSpec.Name,
					ContainerID: "container-2",
					MachineID:   "machine-1",
					MachineName: "machine-1",
				},
				&operation.RunContainerOperation{
					ServiceID:   "service-1",
					MachineID:   "machine-1",
					MachineName: "machine-1",
					Replaces:    &container1,
					Order:       api.UpdateOrderStopFirst,
				},
				&operation.RemoveContainerOperation{
					MachineID:   "machine-1",
					MachineName: "machine-1",
					Container:   container2WithPort9090,
				},
			},
		},
		{
			name: "multiple running containers but only one has port conflict",
			containers: []api.ServiceContainer{
				container1,
				container2WithPort3000,
			},
			spec: api.ServiceSpec{
				Container: api.ContainerSpec{Image: "nginx:latest"},
				Ports: []api.PortSpec{
					{ContainerPort: 8080, PublishedPort: 8080, Protocol: "tcp", Mode: api.PortModeHost},
				},
			},
			// Container-2 has no conflicting ports, so no StopContainerOperation for it.
			expectedOps: []operation.Operation{
				&operation.RunContainerOperation{
					ServiceID:   "service-1",
					MachineID:   "machine-1",
					MachineName: "machine-1",
					Replaces:    &container1,
					Order:       api.UpdateOrderStopFirst,
				},
				&operation.RemoveContainerOperation{
					MachineID:   "machine-1",
					MachineName: "machine-1",
					Container:   container2WithPort3000,
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			plan := ServicePlan{ServiceID: "service-1", Spec: tt.spec}
			opts := Options{ForceRecreate: tt.forceRecreate}
			opts.planGlobal(&plan, &pb.MachineInfo{Id: "machine-1", Name: "machine-1"}, tt.containers)
			assertOperationsEqual(t, tt.expectedOps, plan.Operations)
		})
	}
}

func TestPlanUpdateInPlace(t *testing.T) {
	t.Parallel()

	state := &scheduler.ClusterState{
		Machines: []*scheduler.Machine{
			{Info: &pb.MachineInfo{Id: "m-1", Name: "machine-1"}},
			{Info: &pb.MachineInfo{Id: "m-2", Name: "machine-2"}},
		},
	}
	newContainer := func(id string, spec api.ServiceSpec) api.ServiceContainer {
		ctr := newServiceContainer(id, container.State{Running: true, Status: "running"})
		ctr.ServiceSpec = spec
		return ctr
	}

	tests := []struct {
		name   string
		change func(spec *api.ServiceSpec)
		// options are the expected in-place update options. Nil means the containers must be recreated.
		options *api.UpdateContainerOptions
	}{
		{
			name:    "service labels",
			change:  func(spec *api.ServiceSpec) { spec.Labels = map[string]string{"tier": "backend"} },
			options: &api.UpdateContainerOptions{ServiceLabels: &map[string]string{"tier": "backend"}},
		},
		{
			name: "CPU and memory limits",
			change: func(spec *api.ServiceSpec) {
				spec.Container.Resources.CPU = 2 * api.Core
				spec.Container.Resources.Memory = 512 * 1024 * 1024
			},
			options: &api.UpdateContainerOptions{
				CPU:    new(int64(2 * api.Core)),
				Memory: new(int64(512 * 1024 * 1024)),
			},
		},
		{
			name:   "remove memory limit",
			change: func(spec *api.ServiceSpec) { spec.Container.Resources.Memory = 0 },
		},
	}

	for _, tt := range tests {
		for _, mode := range []string{api.ServiceModeReplicated, api.ServiceModeGlobal} {
			t.Run(tt.name+"/"+mode, func(t *testing.T) {
				currentSpec := api.ServiceSpec{
					Name: "app",
					Mode: mode,
					Container: api.ContainerSpec{
						Image: "nginx:latest",
						Resources: api.ContainerResources{
							CPU:    api.Core,
							Memory: 256 * 1024 * 1024,
						},
					},
					Labels:    map[string]string{"tier": "frontend"},
					PreDeploy: &api.PreDeployHook{Command: []string{"db", "migrate"}},
				}
				if mode == api.ServiceModeReplicated {
					currentSpec.Replicas = 2
				}
				newSpec := currentSpec.Clone()
				tt.change(&newSpec)

				ctr1 := newContainer("container-1", currentSpec)
				ctr2 := newContainer("container-2", currentSpec)
				svc := &api.Service{
					ID:   "svc-1",
					Name: "app",
					Mode: mode,
					Containers: []api.MachineServiceContainer{
						{MachineID: "m-1", MachineName: "machine-1", Container: ctr1},
						{MachineID: "m-2", MachineName: "machine-2", Container: ctr2},
					},
				}

				plan, err := (Options{}).plan(state, svc, newSpec)
				require.NoError(t, err)

				if tt.options == nil {
					require.NotEmpty(t, plan.Operations)
					for _, op := range plan.Operations {
						_, isUpdate := op.(*operation.UpdateContainerOperation)
						assert.False(t, isUpdate, "Expected containers to be recreated, got %s", op.Format())
					}
					return
				}
				// Replicated placement shuffles the machines.
				assert.ElementsMatch(t, []operation.Operation{
					&operation.UpdateContainerOperation{
						MachineID:   "m-1",
						MachineName: "machine-1",
						Container:   ctr1,
						Options:     *tt.options,
					},
					&operation.UpdateContainerOperation{
						MachineID:   "m-2",
						MachineName: "machine-2",
						Container:   ctr2,
						Options:     *tt.options,
					},
				}, plan.Operations)
			})
		}
	}
}

func TestPreDeployOperations(t *testing.T) {
	hook := &api.PreDeployHook{
		Command: []string{"db", "migrate"},
	}

	state := &scheduler.ClusterState{
		Machines: []*scheduler.Machine{
			{Info: &pb.MachineInfo{Id: "m-1", Name: "machine-1"}},
			{Info: &pb.MachineInfo{Id: "m-2", Name: "machine-2"}},
			{Info: &pb.MachineInfo{Id: "m-3", Name: "machine-3"}},
		},
	}

	runningHook1 := newServiceContainer("running-hook-1", container.State{Running: true, Status: "running"})
	runningHook2 := newServiceContainer("running-hook-2", container.State{Running: true, Status: "running"})

	tests := []struct {
		name     string
		plan     ServicePlan
		svc      *api.Service
		expected []operation.Operation
	}{
		{
			name: "no pre-deploy hook in spec",
			plan: ServicePlan{
				ServiceID:   "svc-1",
				ServiceName: "app",
				Spec:        api.ServiceSpec{},
				Operations: []operation.Operation{
					&operation.RunContainerOperation{MachineID: "m-1", MachineName: "machine-1"},
				},
			},
			expected: nil,
		},
		{
			name: "plan has RunContainerOperation",
			plan: ServicePlan{
				ServiceID:   "svc-1",
				ServiceName: "app",
				Spec:        api.ServiceSpec{PreDeploy: hook},
				Operations: []operation.Operation{
					&operation.RunContainerOperation{MachineID: "m-1", MachineName: "machine-1"},
				},
			},
			expected: []operation.Operation{
				&operation.RunPreDeployOperation{
					ServiceID:   "svc-1",
					MachineID:   "m-1",
					MachineName: "machine-1",
				},
			},
		},
		{
			name: "plan has a replacement",
			plan: ServicePlan{
				ServiceID:   "svc-1",
				ServiceName: "app",
				Spec:        api.ServiceSpec{PreDeploy: hook},
				Operations: []operation.Operation{
					&operation.RunContainerOperation{Replaces: &api.ServiceContainer{}, MachineID: "m-2", MachineName: "machine-2"},
				},
			},
			expected: []operation.Operation{
				&operation.RunPreDeployOperation{
					ServiceID:   "svc-1",
					MachineID:   "m-2",
					MachineName: "machine-2",
				},
			},
		},
		{
			name: "plan has only UpdateContainerOperation",
			plan: ServicePlan{
				ServiceID:   "svc-1",
				ServiceName: "app",
				Spec:        api.ServiceSpec{PreDeploy: hook},
				Operations: []operation.Operation{
					&operation.UpdateContainerOperation{MachineID: "m-1", MachineName: "machine-1"},
				},
			},
			expected: nil,
		},
		{
			name: "plan has only RemoveContainerOperation",
			plan: ServicePlan{
				ServiceID:   "svc-1",
				ServiceName: "app",
				Spec:        api.ServiceSpec{PreDeploy: hook},
				Operations: []operation.Operation{
					&operation.RemoveContainerOperation{MachineID: "m-1", MachineName: "machine-1"},
				},
			},
			expected: nil,
		},
		{
			name: "plan has only StopContainerOperation",
			plan: ServicePlan{
				ServiceID:   "svc-1",
				ServiceName: "app",
				Spec:        api.ServiceSpec{PreDeploy: hook},
				Operations: []operation.Operation{
					&operation.StopContainerOperation{MachineID: "m-1", MachineName: "machine-1"},
				},
			},
			expected: nil,
		},
		{
			name: "empty plan with no operations",
			plan: ServicePlan{
				ServiceID:   "svc-1",
				ServiceName: "app",
				Spec:        api.ServiceSpec{PreDeploy: hook},
			},
			expected: nil,
		},
		{
			name: "stopped hook containers are collected for cleanup",
			plan: ServicePlan{
				ServiceID:   "svc-1",
				ServiceName: "app",
				Spec:        api.ServiceSpec{PreDeploy: hook},
				Operations: []operation.Operation{
					&operation.RunContainerOperation{MachineID: "m-1", MachineName: "machine-1"},
				},
			},
			svc: &api.Service{
				HookContainers: []api.MachineServiceContainer{
					{MachineID: "m-1", Container: newServiceContainer("old-hook-1", container.State{Status: "exited"})},
				},
			},
			expected: []operation.Operation{
				&operation.RemoveContainerOperation{MachineID: "m-1", MachineName: "machine-1", Container: newServiceContainer("old-hook-1", container.State{Status: "exited"})},
				&operation.RunPreDeployOperation{
					ServiceID:   "svc-1",
					MachineID:   "m-1",
					MachineName: "machine-1",
				},
			},
		},
		{
			name: "running hook containers are stopped before run",
			plan: ServicePlan{
				ServiceID:   "svc-1",
				ServiceName: "app",
				Spec:        api.ServiceSpec{PreDeploy: hook},
				Operations: []operation.Operation{
					&operation.RunContainerOperation{MachineID: "m-1", MachineName: "machine-1"},
				},
			},
			svc: &api.Service{
				HookContainers: []api.MachineServiceContainer{
					{MachineID: "m-2", Container: runningHook1},
				},
			},
			expected: []operation.Operation{
				&operation.RemoveContainerOperation{
					MachineID:   "m-2",
					MachineName: "machine-2",
					Container:   runningHook1,
				},
				&operation.RunPreDeployOperation{
					ServiceID:   "svc-1",
					MachineID:   "m-1",
					MachineName: "machine-1",
				},
			},
		},
		{
			name: "mixed stopped and running hook containers and mixed container operations",
			plan: ServicePlan{
				ServiceID:   "svc-1",
				ServiceName: "app",
				Spec:        api.ServiceSpec{PreDeploy: hook},
				Operations: []operation.Operation{
					&operation.StopContainerOperation{MachineID: "m-1", MachineName: "machine-1"},
					&operation.RemoveContainerOperation{MachineID: "m-1", MachineName: "machine-1"},
					&operation.RunContainerOperation{Replaces: &api.ServiceContainer{}, MachineID: "m-2", MachineName: "machine-2"},
					&operation.RunContainerOperation{MachineID: "m-3", MachineName: "machine-3"},
					&operation.RemoveContainerOperation{MachineID: "m-3", MachineName: "machine-3"},
				},
			},
			svc: &api.Service{
				HookContainers: []api.MachineServiceContainer{
					{MachineID: "m-1", Container: newServiceContainer("stopped-hook",
						container.State{Status: "exited"})},
					{MachineID: "m-1", Container: runningHook1},
					{MachineID: "m-3", Container: runningHook2},
				},
			},
			expected: []operation.Operation{
				&operation.RemoveContainerOperation{MachineID: "m-1", MachineName: "machine-1", Container: newServiceContainer("stopped-hook", container.State{Status: "exited"})},
				&operation.RemoveContainerOperation{
					MachineID: "m-1", MachineName: "machine-1", Container: runningHook1,
				},
				&operation.RemoveContainerOperation{
					MachineID:   "m-3",
					MachineName: "machine-3",
					Container:   runningHook2,
				},
				&operation.RunPreDeployOperation{
					ServiceID:   "svc-1",
					MachineID:   "m-2",
					MachineName: "machine-2",
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.plan.preDeployOperations(state, tt.svc)
			if tt.expected == nil {
				assert.Nil(t, result)
				return
			}
			assertOperationsEqual(t, tt.expected, result)
		})
	}
}

// newServiceContainer creates an api.ServiceContainer with the given ID and state.
func newServiceContainer(id string, state container.State) api.ServiceContainer {
	return api.ServiceContainer{Container: api.Container{
		InspectResponse: container.InspectResponse{
			ContainerJSONBase: &container.ContainerJSONBase{
				ID:    id,
				State: &state,
			},
			Config: &container.Config{},
		},
	}}
}

// assertOperationsEqual compares expected and actual operations, ignoring the Spec field
// which is passed separately to the function and not the focus of these tests.
func assertOperationsEqual(t *testing.T, expected, actual []operation.Operation) {
	t.Helper()
	opts := cmp.Options{
		cmpopts.IgnoreFields(operation.RunContainerOperation{}, "Spec"),
		cmpopts.IgnoreFields(operation.RunPreDeployOperation{}, "Spec"),
		cmpopts.IgnoreUnexported(api.Container{}),
	}
	if diff := cmp.Diff(expected, actual, opts); diff != "" {
		t.Errorf("operations mismatch (-expected +actual):\n%s", diff)
	}
}

func TestResumeCreatedReplica(t *testing.T) {
	state := &scheduler.ClusterState{Machines: []*scheduler.Machine{{Info: &pb.MachineInfo{Id: "host", Name: "host"}}}}
	spec := api.ServiceSpec{Name: "app", Mode: api.ServiceModeReplicated, Replicas: 1, Container: api.ContainerSpec{Image: "app:v2"}}
	for _, tc := range []struct {
		status, image, order string
		force, resume        bool
	}{
		{"created", "app:v2", "", false, true},
		{"created", "app:v2", api.UpdateOrderStopFirst, false, false},
		{"created", "app:v1", "", false, false},
		{"created", "app:v2", "", true, false},
		{"exited", "app:v2", "", false, false},
	} {
		spec.UpdateConfig.Order = tc.order
		c := newServiceContainer("candidate", container.State{Status: tc.status})
		c.ServiceSpec = spec.Clone()
		c.ServiceSpec.Container.Image = tc.image
		svc := &api.Service{ID: "svc", Name: spec.Name, Mode: spec.Mode, Containers: []api.MachineServiceContainer{{MachineID: "host", Container: c}}}
		plan, err := (Options{ForceRecreate: tc.force}).plan(state, svc, spec)
		require.NoError(t, err)
		require.Len(t, plan.Operations, 1)
		require.IsType(t, &operation.RunContainerOperation{}, plan.Operations[0])
		run := plan.Operations[0].(*operation.RunContainerOperation)
		if tc.resume {
			require.Equal(t, "candidate", run.CreatedID)
			require.Nil(t, run.Replaces)
		} else {
			require.Empty(t, run.CreatedID)
			require.Equal(t, &c, run.Replaces)
		}
	}
}

func TestPlanUsesIngressOwnersInExecutionOrder(t *testing.T) {
	state := &scheduler.ClusterState{
		Machines: []*scheduler.Machine{
			{Info: &pb.MachineInfo{Id: "a", Name: "east"}},
			{Info: &pb.MachineInfo{Id: "b", Name: "west"}},
		},
	}
	spec := api.ServiceSpec{
		Name: api.CaddyServiceName, Mode: api.ServiceModeGlobal,
		Placement: api.Placement{Machines: []string{"east"}},
		Container: api.ContainerSpec{Image: "caddy:2"},
	}
	_, err := (Options{}).plan(state, nil, spec)
	require.NoError(t, err)
	require.Equal(t, []string{"a"}, state.Proxies)
	current := &api.Service{Containers: []api.MachineServiceContainer{{MachineID: "a", MachineName: "east"}}}
	current.Containers[0].Container.ContainerJSONBase = &container.ContainerJSONBase{ID: "old"}
	current.Containers[0].Container.Config = &container.Config{}
	current.Containers[0].Container.State = &container.State{}
	current.Containers[0].Container.ServiceSpec = spec

	before := state.Proxies
	spec.Placement.Machines = []string{"west"}
	_, err = (Options{}).plan(state, current, spec)
	require.NoError(t, err)
	require.Equal(t, []string{"b"}, state.Proxies)
	require.Equal(t, []string{"a"}, before)
}

func TestCaddyGrantFollowsPlannedPlacement(t *testing.T) {
	state := &scheduler.ClusterState{
		Machines: []*scheduler.Machine{
			{Info: &pb.MachineInfo{Id: "a", Name: "east", CaddyIngress: true}},
			{Info: &pb.MachineInfo{Id: "b", Name: "west"}},
		},
	}
	spec := api.ServiceSpec{
		Name: api.CaddyServiceName, Mode: api.ServiceModeGlobal,
		Labels:    map[string]string{api.LabelCaddyManaged: ""},
		Placement: api.Placement{Machines: []string{"west"}},
		Container: api.ContainerSpec{Image: "caddy:2"},
	}
	plan, err := (Options{}).plan(state, nil, spec)
	require.NoError(t, err)
	require.Equal(t, &operation.SetCaddyIngress{MachineIDs: []string{"b"}, MachineNames: []string{"west"}}, plan.Operations[0])
	require.Contains(t, plan.Format(), "share HTTPS certificates and keys with west")
	state.Machines[0].Info.CaddyIngress = false
	state.Machines[1].Info.CaddyIngress = true
	plan, err = (Options{}).plan(state, nil, spec)
	require.NoError(t, err)
	require.IsType(t, &operation.RunContainerOperation{}, plan.Operations[0])

	for _, module := range []string{"redis", "file_system /custom"} {
		spec.Caddy = &api.CaddySpec{Config: "{\n storage " + module + "\n}"}
		plan, err = (Options{}).plan(state, nil, spec)
		require.NoError(t, err)
		require.Equal(t, &operation.SetCaddyIngress{}, plan.Operations[0])
	}
	spec.Caddy = nil
	// Replacing managed Caddy with an unrelated service of the same name revokes access.
	spec.Labels = nil
	plan, err = (Options{}).plan(state, nil, spec)
	require.NoError(t, err)
	require.Equal(t, &operation.SetCaddyIngress{}, plan.Operations[0])
}
