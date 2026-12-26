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

type memberPortal struct {
	Members   *members.Handler
	provision *memberProvision
}

type memberRunner struct {
	*nodeFleet
	store   *members.Store
	bastion *bastion.Handler
}

type memberProvision struct {
	runner          *memberRunner
	commands        memberCommandQueue
	executor        memberExecQueue
	mu              sync.Mutex
	active          map[string]context.CancelFunc
	running         sync.WaitGroup
	provisionCancel context.CancelFunc
	provisionWake   chan struct{}
}

func newMemberPortal(fleet *nodeFleet) (*memberPortal, error) {
	store := &members.Store{Database: fleet.DB, Workers: workerNames}
	access, err := bastion.NewHandler(fleet.DB, store)
	if err != nil {
		return nil, err
	}
	if err = fleet.DB.Transaction(resumeProvision); err != nil {
		access.Close()
		return nil, err
	}
	runner := &memberRunner{nodeFleet: fleet, store: store, bastion: access}
	ctx, cancel := context.WithCancel(context.Background())
	p := &memberProvision{
		runner: runner, active: make(map[string]context.CancelFunc),
		provisionCancel: cancel, provisionWake: make(chan struct{}, 1),
		commands: memberCommandQueue{jobs: make(chan *memberCommand), stopped: ctx.Done()},
	}
	portal := &memberPortal{Members: members.NewHandler(store, p.registerMember), provision: p}
	portal.Members.Options = runner.registrationOptions
	const commandWorkers = 3
	for range commandWorkers {
		p.running.Add(1)
		go p.commands.serve(runner, &p.running)
	}
	p.running.Add(1)
	go p.provisionLoop(ctx)
	return portal, nil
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
	p.executor.running.Wait()
}

func (p *memberProvision) endMember(id string) {
	p.mu.Lock()
	cancel := p.active[id]
	delete(p.active, id)
	p.mu.Unlock()
	cancel()
	p.running.Done()
}

func (p *memberProvision) wakeProvision() {
	select {
	case p.provisionWake <- struct{}{}:
	default:
	}
}

// Registration, authorization and durable reservations never wait for remote workers.
type memberCommandQueue struct {
	jobs    chan *memberCommand
	stopped <-chan struct{}
}

type memberAction uint8

const (
	registerAccount memberAction = iota + 1
	retryResources
	changeKeys
	reserveContainer
	beginDelete
)

type memberCommand struct {
	action       memberAction
	id, actor    string
	keys         string
	registration *members.Registration
	token        string
	member       members.Member
	choice       members.ContainerChoice
	assignment   memberAssignment
	ctx          context.Context
	result       chan error
}

func (p *memberProvision) registerMember(ctx context.Context, req members.Registration, token string) (members.Member, error) {
	cmd := &memberCommand{action: registerAccount, registration: &req, token: token}
	if err := p.commands.submit(ctx, cmd); err != nil {
		return members.Member{}, err
	}
	p.wakeProvision()
	return cmd.member, nil
}

func (p *memberProvision) retryMemberResources(ctx context.Context, id, actor string) error {
	return p.commands.submit(ctx, &memberCommand{action: retryResources, id: id, actor: actor})
}

// Once accepted, wait through commit even on cancellation. The caller still owns active[id].
func (q *memberCommandQueue) submit(ctx context.Context, cmd *memberCommand) error {
	cmd.ctx = ctx
	cmd.result = make(chan error, 1)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-q.stopped:
		return httpapi.NewError(503, "总控正在关闭")
	case q.jobs <- cmd:
	}
	return <-cmd.result
}

func (q *memberCommandQueue) serve(r *memberRunner, running *sync.WaitGroup) {
	defer running.Done()
	for {
		select {
		case <-q.stopped:
			return
		case cmd := <-q.jobs:
			select {
			case <-q.stopped:
				cmd.result <- httpapi.NewError(503, "总控正在关闭")
				return
			default:
				cmd.result <- cmd.apply(r)
			}
		}
	}
}

func (cmd *memberCommand) apply(r *memberRunner) error {
	if err := cmd.ctx.Err(); err != nil {
		return err
	}
	switch cmd.action {
	case registerAccount:
		var err error
		if cmd.token == "" {
			cmd.member, err = r.store.RegisterWith(*cmd.registration, r.reserveRegistration)
		} else {
			cmd.member, err = r.store.RegisterWithToken(*cmd.registration, r.reserveRegistration, cmd.token)
		}
		return err
	case retryResources:
		return r.retryMember(cmd.id, cmd.actor)
	case changeKeys:
		return r.updateMemberKeys(cmd.id, cmd.keys)
	case beginDelete:
		return r.reserveDeleteMember(cmd.id, cmd.actor)
	case reserveContainer:
		var err error
		cmd.assignment, err = r.reserveAssignment(cmd.id, cmd.actor, cmd.choice)
		return err
	default:
		return errors.New("无效的使用者资源操作")
	}
}

type memberExecQueue struct {
	platform.WorkQueue[memberExecTask]
	running sync.WaitGroup
}

type memberAssignment struct {
	node, username, key string
	newWork             bool
}

type memberExecTask struct {
	ctx        context.Context
	id         string
	assignment *memberAssignment
	result     chan error
}

func (q *memberExecQueue) submit(r *memberRunner, task memberExecTask) error {
	task.result = make(chan error, 1)
	if q.Submit(task.id, task) {
		q.running.Add(1)
		go q.process(r, task.id)
	}
	return <-task.result
}

func (q *memberExecQueue) process(r *memberRunner, id string) {
	defer q.running.Done()
	for {
		task, ok := q.Next(id)
		if !ok {
			return
		}
		task.result <- task.apply(r)
	}
}

func (task memberExecTask) apply(r *memberRunner) error {
	if err := task.ctx.Err(); err != nil {
		return err
	}
	a := task.assignment
	if a == nil {
		return r.provisionMember(task.ctx, task.id)
	}
	err := r.applyMemberNode(task.ctx, task.id, a.node, a.username, a.key, false)
	// An assignment must not acknowledge older work such as pending key delivery.
	if a.newWork && task.ctx.Err() == nil {
		err = errors.Join(err, finishMemberWork(r.DB, task.id, false))
	}
	return err
}

func pendingMembers(ctx context.Context, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(ctx, "SELECT member_id FROM member_work WHERE pending=1 ORDER BY member_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

const reconcileLimit = 8

func (p *memberProvision) provisionLoop(ctx context.Context) {
	defer p.running.Done()
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	slots := make(chan struct{}, reconcileLimit)
	for ctx.Err() == nil {
		ids, err := pendingMembers(ctx, p.runner.DB.SQL)
		if err != nil && ctx.Err() == nil {
			log.Printf("member queue: %v", err)
		}
		for _, id := range ids {
			select {
			case <-ctx.Done():
				return
			case slots <- struct{}{}:
			}
			run, err := p.beginMember(ctx, id)
			if err != nil {
				<-slots
				continue
			}
			go func() {
				defer func() { <-slots }()
				defer p.endMember(id)
				err := p.executor.submit(p.runner, memberExecTask{ctx: run, id: id})
				if err != nil && ctx.Err() == nil {
					log.Printf("member resource %s: %v", id, err)
				}
			}()
		}
		select {
		case <-ctx.Done():
			return
		case <-p.provisionWake:
		case <-ticker.C:
		}
	}
}
