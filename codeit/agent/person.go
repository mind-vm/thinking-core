package agent

import (
	"context"
	"os"

	"github.com/mind-vm/thinking-core/sandbox"
)

// person is the run's way to whoever sits in front of it. It is the gate's
// Approvals and its GrantStore at once, because the gate stores every yes as
// a grant and only the person's answer says whether this one is to be
// remembered. The gate calls Grant directly after RequestApproval, on the
// script's own goroutine, so one field between the two is enough.
type person struct {
	ctx    context.Context
	send   func(Msg)
	grants sandbox.GrantStore
	root   *os.Root
	always bool
}

func (p *person) RequestApproval(ctx context.Context, c sandbox.Call, question, reason string) (bool, error) {
	p.always = false
	reply := make(chan Answer, 1)
	p.send(Approval{
		Func: c.Name, Class: c.Class, Targets: c.Targets, Args: c.Args,
		Question: question, Reason: reason, Preview: p.preview(c),
		Reply: func(a Answer) { offer(reply, a) },
	})
	var a Answer
	// The script's clock stops while a person thinks.
	err := c.Sandbox().WhileWaiting(func() error {
		select {
		case a = <-reply:
			return nil
		case <-p.ctx.Done():
			return context.Cause(p.ctx)
		}
	})
	switch {
	case err != nil:
		return false, err
	case a.Allow:
		p.always = a.Always
		return true, nil
	case a.Reason != "":
		return false, &sandbox.DeclinedError{Reason: a.Reason}
	}
	return false, nil
}

func (p *person) Granted(ctx context.Context, k sandbox.GrantKey) (bool, error) {
	return p.grants.Granted(ctx, k)
}

func (p *person) Grant(ctx context.Context, k sandbox.GrantKey, label string) error {
	if !p.always {
		return nil
	}
	return p.grants.Grant(ctx, k, label)
}

// Request implements sandbox.InputRequester for ask(). The pack stops the
// clock itself.
func (p *person) Request(req sandbox.InputRequestData) (any, error) {
	reply := make(chan any, 1)
	p.send(Question{InputRequestData: req, Reply: func(v any) { offer(reply, v) }})
	select {
	case v := <-reply:
		return v, nil
	case <-p.ctx.Done():
		return nil, context.Cause(p.ctx)
	}
}

// offer drops a second reply instead of blocking a UI that sends two.
func offer[T any](ch chan T, v T) {
	select {
	case ch <- v:
	default:
	}
}
