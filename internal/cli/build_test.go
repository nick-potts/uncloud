package cli

import (
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/stretchr/testify/require"
)

func TestBuildSelection(t *testing.T) {
	build := func(name, context string) types.ServiceConfig {
		s := types.ServiceConfig{Name: name, Build: &types.BuildConfig{}}
		if context != "" {
			s.Build.AdditionalContexts = types.Mapping{"source": "service:" + context}
		}
		return s
	}
	web, lib, base, db := build("web", "lib"), build("lib", "base"), build("base", ""), build("db", "")
	base.Profiles = []string{"builder"}
	web.DependsOn = types.DependsOnConfig{"db": {Condition: types.ServiceConditionStarted, Required: true}}
	project := &types.Project{
		Services:         types.Services{"web": web, "lib": lib, "db": db},
		DisabledServices: types.Services{"base": base},
	}
	for _, test := range []struct {
		selected []string
		deps     bool
		want     []string
	}{
		{nil, false, []string{"web", "db", "lib", "base"}},
		{[]string{"web"}, false, []string{"web", "lib", "base"}},
		{[]string{"web"}, true, []string{"web", "lib", "base", "db"}},
		{[]string{"lib", "base"}, false, []string{"lib", "base"}},
	} {
		got, err := ServicesThatNeedBuild(project, test.selected, test.deps)
		require.NoError(t, err)
		var names []string
		for _, s := range got {
			names = append(names, s.Name)
		}
		require.ElementsMatch(t, test.want, names)
	}
}
