package architecture

import (
	"strings"
	"testing"
)

func TestPluginAndModuleLoggingBoundaries(t *testing.T) {
	root := repositoryRoot(t)
	imports := collectImports(t, root)

	for pkg, deps := range imports {
		isModule := pkg == modulePath+"/internal/module" || strings.HasPrefix(pkg, modulePath+"/internal/module/")
		isPlugin := strings.HasPrefix(pkg, modulePath+"/plugins/")
		if !isModule && !isPlugin {
			continue
		}
		for dep := range deps {
			if dep == "go.uber.org/zap" || strings.HasPrefix(dep, "go.uber.org/zap/") {
				t.Errorf("production package %s must not import zap (%s); use internal/logging", pkg, dep)
			}
			if dep == modulePath+"/internal/logging/zaplog" || strings.HasPrefix(dep, modulePath+"/internal/logging/zaplog/") {
				t.Errorf("production package %s must not import zaplog adapter (%s); use internal/logging", pkg, dep)
			}
		}
	}
}

func TestServicesLoggingBoundaries(t *testing.T) {
	root := repositoryRoot(t)
	imports := collectImports(t, root)

	for pkg, deps := range imports {
		if pkg != modulePath+"/internal/services" && !strings.HasPrefix(pkg, modulePath+"/internal/services/") {
			continue
		}
		for dep := range deps {
			if dep == "go.uber.org/zap" || strings.HasPrefix(dep, "go.uber.org/zap/") {
				t.Errorf("production package %s must not import zap (%s); use internal/logging", pkg, dep)
			}
			if dep == modulePath+"/internal/logging/zaplog" || strings.HasPrefix(dep, modulePath+"/internal/logging/zaplog/") {
				t.Errorf("production package %s must not import zaplog adapter (%s); use internal/logging", pkg, dep)
			}
		}
	}
}

func TestGlobalZapAndZaplogProductionBoundaries(t *testing.T) {
	root := repositoryRoot(t)
	imports := collectImports(t, root)

	for pkg, deps := range imports {
		if pkg == modulePath+"/internal/app" || pkg == modulePath+"/internal/logging/zaplog" {
			continue
		}
		for dep := range deps {
			if dep == "go.uber.org/zap" || strings.HasPrefix(dep, "go.uber.org/zap/") {
				t.Errorf("production package %s must not import zap (%s); use internal/logging", pkg, dep)
			}
			if dep == modulePath+"/internal/logging/zaplog" || strings.HasPrefix(dep, modulePath+"/internal/logging/zaplog/") {
				t.Errorf("production package %s must not import zaplog adapter (%s); use internal/logging", pkg, dep)
			}
		}
	}
}
