package scanner

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestUsesBicepRegistryModule(t *testing.T) {
	tests := []struct {
		name  string
		files map[string]string
		want  bool
	}{
		{
			name:  "local module only",
			files: map[string]string{"main.bicep": "module st './storage.bicep' = {\n  name: 'st'\n}\n"},
		},
		{
			name:  "registry module",
			files: map[string]string{"main.bicep": "module st 'br:myreg.azurecr.io/bicep/storage:v1' = {}\n"},
			want:  true,
		},
		{
			name:  "registry alias",
			files: map[string]string{"main.bicep": "module st 'br/public:avm/res/storage/storage-account:0.9.0' = {}\n"},
			want:  true,
		},
		{
			name:  "template spec",
			files: map[string]string{"main.bicep": "module st 'ts:00000000-0000-0000-0000-000000000000/rg/spec:1.0' = {}\n"},
			want:  true,
		},
		{
			name:  "template spec alias",
			files: map[string]string{"main.bicep": "module st 'ts/CoreSpecs:storage:v1' = {}\n"},
			want:  true,
		},
		{
			name:  "nested module file",
			files: map[string]string{"main.bicep": "module m './mods/m.bicep' = {}\n", "mods/m.bicep": "module x 'br/public:avm/x:1.0' = {}\n"},
			want:  true,
		},
		{
			name:  "bicepparam using registry module",
			files: map[string]string{"main.bicepparam": "using 'br/public:avm/res/storage/storage-account:0.9.0'\n"},
			want:  true,
		},
		{
			name:  "upper-case suffix",
			files: map[string]string{"MAIN.BICEP": "module st 'br:myreg.azurecr.io/storage:v1' = {}\n"},
			want:  true,
		},
		{
			name:  "ref in a non-bicep file",
			files: map[string]string{"main.bicep": "param x string\n", "README.md": "module st 'br:myreg.azurecr.io/storage:v1'\n"},
		},
		{
			name:  "ref in a skipped dir",
			files: map[string]string{"main.bicep": "param x string\n", "node_modules/x/main.bicep": "module st 'br:myreg.azurecr.io/storage:v1' = {}\n"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, content := range tt.files {
				writeFile(t, filepath.Join(dir, name), content)
			}
			assert.Equal(t, tt.want, usesBicepRegistryModule(dir))
		})
	}
}
