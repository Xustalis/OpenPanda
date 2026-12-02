// SPDX-License-Identifier: AGPL-3.0-or-later

package askengine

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
