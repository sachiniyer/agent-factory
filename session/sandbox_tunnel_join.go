package session

// Supervisor generations and their join (#8333).
//
// suspendTransport retires the incumbent tunnel supervisor by closing the
// pausedCh it captured, and every gate that loop passes reads that capture —
// so a retired loop can never publish a generation. A gate is only checked
// between steps, though: a retired loop already past one is still running
// its step — a readiness probe of up to sandboxTunnelReadyTimeout, or
// clearStaleCallbackSocket's `rm -f` over ssh — and a quick resume that lifts
// paused under it lets that step land on the resumed host. The rm in
// particular unlinks the callback socket the successor's tunnel just bound.
// resumeTransport therefore joins every retired loop before the flag lifts:
// two supervisors never run on one provisioner at the same time.

// startSupervisor launches the transport supervisor. The generation tokens and
// the exit channel are taken synchronously, before the goroutine exists, so a
// suspend that lands before the goroutine is scheduled still retires it and
// still has its exit to join.
func (p *sandboxProvisioner) startSupervisor() {
	run := p.newSupervisor()
	go run()
}

// newSupervisor registers one supervisor generation under reapMu and returns
// its loop. The loop closes its exit channel when it returns, whatever the
// reason.
func (p *sandboxProvisioner) newSupervisor() func() {
	p.reapMu.Lock()
	stoppedCh := p.stoppedChanLocked()
	pausedCh := p.pausedChanLocked()
	exited := make(chan struct{})
	live := p.supervisorExits[:0]
	for _, ch := range p.supervisorExits {
		select {
		case <-ch:
		default:
			live = append(live, ch)
		}
	}
	p.supervisorExits = append(live, exited)
	p.reapMu.Unlock()
	return func() {
		defer close(exited)
		p.superviseTunnelLoop(stoppedCh, pausedCh)
	}
}

// retireSupervisorsLocked hands every running supervisor to the next
// resumeTransport's join. The caller holds reapMu and has just closed the
// generation token those supervisors captured.
func (p *sandboxProvisioner) retireSupervisorsLocked() {
	p.retiredSupervisorExits = append(p.retiredSupervisorExits, p.supervisorExits...)
	p.supervisorExits = nil
}

// joinRetiredSupervisors waits until every retired supervisor has returned.
// It must not hold reapMu: the loops take it on their way out. The wait is
// bounded by the longest step a loop can be inside — the readiness probe's
// timeout or one short ssh step — because every step re-checks the token
// right after it.
func (p *sandboxProvisioner) joinRetiredSupervisors() {
	p.reapMu.Lock()
	retired := p.retiredSupervisorExits
	p.retiredSupervisorExits = nil
	p.reapMu.Unlock()
	for _, ch := range retired {
		<-ch
	}
}
