package cluster

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"sync"
	"time"

	"project-alpha/internal/bastion"
	"project-alpha/internal/httpapi"
	"project-alpha/internal/members"
	"project-alpha/internal/platform"
)

type memberWorkers struct {
	*nodeFleet
	store   *members.Store
	Bastion *bastion.Handler
}

type memberProvision struct {
	memberWorkers
	Members         *members.Handler
	mu              sync.Mutex
	active          map[string]context.CancelFunc
	running         sync.WaitGroup
	provisionCancel context.CancelFunc
	provisionWake   chan struct{}
	jobs            chan memberJob
	stopped         <-chan struct{}
}

// Admission is nonblocking. Only bookkeeping holds the mutex, never node I/O.
func (p *memberProvision) beginMember(ctx context.Context, id string) (context.Context, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.provisionCancel == nil {
		return nil, httpapi.NewError(503, "总控正在关闭")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.active[id] != nil {
		return nil, httpapi.NewError(409, "使用者资源操作正在执行，请稍后重试")
	}
	run, cancel := context.WithCancel(ctx)
	p.active[id] = cancel
	p.running.Add(1)
	return run, nil
}

func (p *memberProvision) beginMemberRequest(w http.ResponseWriter, r *http.Request, id string, body any) (context.Context, error) {
	if err := httpapi.DecodeBody(w, r, body); err != nil {
		return nil, err
	}
	return p.beginMember(r.Context(), id)
}

func (p *memberProvision) stopProvision() {
	p.mu.Lock()
	if p.provisionCancel != nil {
		p.provisionCancel()
		p.provisionCancel = nil
		for _, cancel := range p.active {
			cancel()
		}
	}
	p.mu.Unlock()
	p.running.Wait()
}

func (p *memberProvision) endMember(id string) {
	p.mu.Lock()
	cancel := p.active[id]
	delete(p.active, id)
	p.mu.Unlock()
	cancel()
	p.running.Done()
}

func newMemberProvision(fleet *nodeFleet) (*memberProvision, error) {
	h := &memberProvision{memberWorkers: memberWorkers{
		nodeFleet: fleet, store: &members.Store{Database: fleet.DB, Workers: workerNames},
	}}
	h.Bastion = bastion.NewHandler(fleet.DB, h.store)
	h.Members = members.NewHandler(h.store, h.registerMember)
	h.Members.Options = h.registrationOptions
	h.provisionWake = make(chan struct{}, 1)
	h.active = make(map[string]context.CancelFunc)
	if err := h.DB.Transaction(resumeProvision); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	h.provisionCancel = cancel
	h.jobs = make(chan memberJob)
	h.stopped = ctx.Done()
	const workers = 8
	h.running.Add(workers + 1)
	for range workers {
		go h.serveMemberJobs(ctx)
	}
	go h.provisionLoop(ctx, h.DB.SQL)
	return h, nil
}

func (p *memberProvision) wakeProvision() {
	select {
	case p.provisionWake <- struct{}{}:
	default:
	}
}

// Both live requests and recovery scans run here. SQLite retains outstanding
// work across restarts. The unbuffered channel carries only the current attempt.
type memberAction uint8

const (
	reconcileMember memberAction = iota + 1
	registerAccount
	retryResources
	assignContainer
	removeMember
	changeKeys
)

type registration struct {
	request members.Registration
	token   string
	member  members.Member
}

func (p *memberProvision) registerMember(ctx context.Context, req members.Registration, token string) (members.Member, error) {
	reg := &registration{request: req, token: token}
	err := p.submit(ctx, memberJob{action: registerAccount, registration: reg})
	if err != nil {
		return members.Member{}, err
	}
	p.wakeProvision()
	return reg.member, nil
}

type memberJob struct {
	registration *registration
	action       memberAction
	id, actor    string
	choice       members.ContainerChoice
	keys         string
	ctx          context.Context
	result       chan error
}

// Once accepted, wait through commit even on cancellation. The caller
// cannot release an existing member while the worker still owns the write.
func (p *memberProvision) submit(ctx context.Context, job memberJob) error {
	job.ctx = ctx
	job.result = make(chan error, 1)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-p.stopped:
		return httpapi.NewError(503, "总控正在关闭")
	case p.jobs <- job:
	}
	return <-job.result
}

func (h *memberProvision) serveMemberJobs(ctx context.Context) {
	defer h.running.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-h.jobs:
			err := job.apply(h)
			if job.result != nil {
				job.result <- err
			} else if err != nil && ctx.Err() == nil {
				log.Printf("member resource %s: %v", job.id, err)
			}
		}
	}
}

func (job memberJob) apply(h *memberProvision) error {
	if err := job.ctx.Err(); err != nil {
		return err
	}
	switch job.action {
	case reconcileMember:
		ctx, err := h.beginMember(job.ctx, job.id)
		if err != nil {
			// A busy member remains queued.
			return nil
		}
		defer h.endMember(job.id)
		return h.provisionMember(ctx, job.id)
	case registerAccount:
		reg := job.registration
		store := h.store
		var err error
		if reg.token == "" {
			reg.member, err = store.RegisterWith(reg.request, h.reserveRegistration)
		} else {
			reg.member, err = store.RegisterWithToken(reg.request, h.reserveRegistration, reg.token)
		}
		return err
	case retryResources:
		return h.retryMember(job.id, job.actor)
	case assignContainer:
		return h.assignMemberContainer(job.ctx, job.id, job.actor, job.choice)
	case removeMember:
		return h.deleteMember(job.ctx, job.id, job.actor)
	case changeKeys:
		return h.updateMemberKeys(job.id, job.keys)
	default:
		return errors.New("无效的使用者资源操作")
	}
}

func (p *memberProvision) provisionLoop(ctx context.Context, db *sql.DB) {
	defer p.running.Done()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for ctx.Err() == nil {
		rows, err := platform.Rows(db.Query("SELECT member_id FROM member_work WHERE pending=1 ORDER BY member_id"))
		if err != nil {
			log.Printf("member queue: %v", err)
		}
		for _, row := range rows {
			select {
			case <-ctx.Done():
				return
			case p.jobs <- memberJob{action: reconcileMember, ctx: ctx, id: row["member_id"].(string)}:
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-p.provisionWake:
		case <-ticker.C:
		}
	}
}
