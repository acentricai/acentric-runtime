package claude

// Signing an account in to Claude, as Claude Code does on a machine with no browser: Claude Code
// prints a link to Claude's sign-in, the person signs in there and is shown a code, and the code
// is given back to Claude Code, which keeps the sign-in in the account's folder.
//
// Only Claude Code's own `claude auth login` is run, and only the link goes out and the code
// in. The account's credential names its folder, and nothing else.

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/acentricai/acentric-runtime/internal/protocol"
	"github.com/acentricai/acentric-runtime/internal/providers"
)

// signInWait is how long a sign-in that was started waits for its code.
const signInWait = 10 * time.Minute

// localSignInCredential is an account's credential: the folder its Claude Code keeps.
type localSignInCredential struct {
	Type string `json:"type"`
	Home string `json:"home"`
}

// waitingSignIn is a sign-in that waits for its code.
type waitingSignIn struct {
	login *login
	home  string
	again bool
	timer *time.Timer
}

func parseLocalHome(raw []byte) (string, error) {
	var cred localSignInCredential
	if err := json.Unmarshal(raw, &cred); err != nil || cred.Type != string(protocol.CredentialLocalSignIn) || !homeIDRe.MatchString(cred.Home) {
		return "", &providers.ProviderError{Kind: protocol.FailureAuth, Message: "This is not a sign-in Claude Code keeps: sign in again"}
	}
	return cred.Home, nil
}

// unreachable is Claude Code failing: Claude could not be asked.
func unreachable(err error) error {
	return &providers.ProviderError{Kind: protocol.FailureOther, Message: err.Error()}
}

func refused(msg string, recoverable bool) error {
	return &providers.ProviderError{Kind: protocol.FailureInvalidRequest, Message: msg, Recoverable: recoverable}
}

func (p *Provider) StartSignIn(ctx context.Context) (providers.PendingSignInData, error) {
	return p.startSignIn(randomID(), false)
}

func (p *Provider) StartSignInAgain(ctx context.Context, existingCredential []byte) (providers.PendingSignInData, error) {
	home, err := parseLocalHome(existingCredential)
	if err != nil {
		return providers.PendingSignInData{}, err
	}
	return p.startSignIn(home, true)
}

func (p *Provider) startSignIn(home string, again bool) (providers.PendingSignInData, error) {
	if _, err := p.program.folderOf(home); err != nil {
		return providers.PendingSignInData{}, unreachable(err)
	}
	// The process lives for as long as the sign-in may be finished.
	l, err := p.program.startLogin(home, signInWait+time.Minute)
	if err != nil {
		if !again {
			_ = p.program.forget(context.Background(), home)
		}
		return providers.PendingSignInData{}, unreachable(err)
	}
	id := randomID()
	w := &waitingSignIn{login: l, home: home, again: again}
	// Given up once it can no longer be finished.
	w.timer = time.AfterFunc(signInWait+time.Minute, func() { p.dropSignIn(id) })
	p.mu.Lock()
	p.signIns[id] = w
	p.mu.Unlock()
	return providers.PendingSignInData{
		Flow:      protocol.SignInFlowCode,
		URL:       l.url,
		ExpiresAt: p.now().Add(signInWait).UnixMilli(),
		State:     id,
	}, nil
}

// dropSignIn stops a sign-in that waits. What a new account's sign-in left is not kept: no
// account has its folder.
func (p *Provider) dropSignIn(id string) {
	p.mu.Lock()
	w, ok := p.signIns[id]
	delete(p.signIns, id)
	p.mu.Unlock()
	if !ok {
		return
	}
	if w.timer != nil {
		w.timer.Stop()
	}
	w.login.cancelNow()
	if !w.again {
		go func() { _ = p.program.forget(context.Background(), w.home) }()
	}
}

func (p *Provider) CompleteSignIn(ctx context.Context, id string, req protocol.CompleteSignInRequest) (providers.SignInCredential, error) {
	p.mu.Lock()
	w, ok := p.signIns[id]
	p.mu.Unlock()
	if !ok {
		return providers.SignInCredential{}, refused("This sign-in is no longer waiting for its code: start another", false)
	}
	code := req.Code
	if trimmed := trimSpace(code); trimmed == "" {
		return providers.SignInCredential{}, refused("Paste the code Claude showed once you signed in", true)
	}
	taken, said, err := w.login.enter(code)
	if err != nil {
		p.dropSignIn(id)
		var pf *programFailed
		if errors.As(err, &pf) {
			return providers.SignInCredential{}, unreachable(err)
		}
		return providers.SignInCredential{}, err
	}
	if !taken {
		return providers.SignInCredential{}, refused("Claude did not take that code: "+said, true)
	}
	p.mu.Lock()
	delete(p.signIns, id)
	p.mu.Unlock()
	w.timer.Stop()
	w.login.cancelNow()
	st, err := p.program.status(ctx, w.home)
	if err == nil && !st.LoggedIn {
		err = refused("Claude Code took the code, and is not signed in", false)
	}
	if err != nil {
		if !w.again {
			_ = p.program.forget(context.Background(), w.home)
		}
		var pf *programFailed
		if errors.As(err, &pf) {
			return providers.SignInCredential{}, unreachable(err)
		}
		return providers.SignInCredential{}, err
	}
	payload, err := json.Marshal(localSignInCredential{Type: string(protocol.CredentialLocalSignIn), Home: w.home})
	if err != nil {
		return providers.SignInCredential{}, err
	}
	var email *string
	if st.Email != "" {
		email = &st.Email
	}
	return providers.SignInCredential{Kind: protocol.CredentialLocalSignIn, Payload: payload, Email: email}, nil
}

func (p *Provider) AbandonSignIn(_ context.Context, id string) error {
	p.dropSignIn(id)
	return nil
}

func (p *Provider) EndAccount(ctx context.Context, credential []byte) error {
	home, err := parseLocalHome(credential)
	if err != nil {
		return err
	}
	if err := p.program.forget(ctx, home); err != nil {
		return unreachable(err)
	}
	return nil
}
