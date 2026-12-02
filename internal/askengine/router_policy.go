// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

import "github.com/Xustalis/OpenPanda/internal/config"

// SetRouterPolicy re-applies the injection and routing policy to the engine's
// scheduler core, so a policy edited at runtime (the console's settings view)
// takes effect without a restart. A no-op on an engine with no card, which has
// no router to configure.
func (e *Engine) SetRouterPolicy(injection config.InjectionConfig, routing config.RoutingConfig) {
	e.schedMu.Lock()
	defer e.schedMu.Unlock()
	if sched := e.sched.Load(); sched != nil {
		sched.SetRouterPolicy(injection, routing)
	}
	e.cfgMu.Lock()
	defer e.cfgMu.Unlock()
	e.cfg.Injection, e.cfg.Routing = injection, routing
	e.appliedRuntime.Injection, e.appliedRuntime.Routing = injection, routing
}

// RefreshRouterPolicy re-applies the current injection and routing policy
// after a config edit. Read it here under both locks so an earlier request
// cannot reinstall the snapshot it held before a concurrent save.
func (e *Engine) RefreshRouterPolicy() {
	e.schedMu.Lock()
	defer e.schedMu.Unlock()
	e.cfgMu.Lock()
	defer e.cfgMu.Unlock()
	injection, routing := e.cfg.Injection, e.cfg.Routing
	if sched := e.sched.Load(); sched != nil {
		sched.SetRouterPolicy(injection, routing)
	}
	e.appliedRuntime.Injection, e.appliedRuntime.Routing = injection, routing
}
