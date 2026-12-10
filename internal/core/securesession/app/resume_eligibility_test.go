package app_test

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/b2bualineage"
	"github.com/aiproxer/aiproxer/internal/core/securesession/adapters/memory"
	"github.com/aiproxer/aiproxer/internal/core/securesession/app"
	"github.com/aiproxer/aiproxer/internal/core/securesession/domain"
)

// Only the fingerprint read is available to the probe; every other store,
// generator and lineage operation panics through a nil embedded port.
type resumeReadOnlyStore struct {
	app.Store
	reader app.Store
	adjust func(*domain.Record)
	err    error
	reads  int
}

func (s *resumeReadOnlyStore) LoadByResumeFingerprint(ctx context.Context, fp domain.TokenFingerprint) (domain.Record, error) {
	s.reads++
	if s.err != nil {
		return domain.Record{}, s.err
	}
	rec, err := s.reader.LoadByResumeFingerprint(ctx, fp)
	if err == nil && s.adjust != nil {
		s.adjust(&rec)
	}
	return rec, err
}

type (
	resumeNoGenerator struct{ app.Generator }
	resumeNoLineage   struct{ app.LineageStore }
)

func TestManager_CheckResumeEligibility_MatchesResumePredicatesWithoutEffects(t *testing.T) {
	t.Parallel()
	loadErr := errors.New("synthetic read unavailable")
	tests := []struct {
		name       string
		input      func(*app.BeginInput)
		record     func(*domain.Record)
		config     func(*app.ManagerConfig)
		loadErr    error
		wantErr    error
		noRead     bool
		newSession bool
		canceled   bool
	}{
		{name: "reference resume"},
		{name: "optional A-leg hint", input: func(in *app.BeginInput) { in.Session.ALegID = "use-stored-a-leg" }},
		{name: "trimmed carrier and owner", input: func(in *app.BeginInput) {
			in.Session.ResumeToken = " \t" + in.Session.ResumeToken + "\n"
			in.Session.SessionID = " " + in.Session.SessionID + " "
			in.Principal.ID = " " + in.Principal.ID + " "
			in.Principal.Issuer = " " + in.Principal.Issuer + " "
		}},
		{name: "wrong token", input: func(in *app.BeginInput) { in.Session.ResumeToken = "synthetic-invalid-token" }, wantErr: domain.ErrSessionNotFound},
		{name: "wrong principal", input: func(in *app.BeginInput) { in.Principal.ID = "another-principal" }, wantErr: domain.ErrSessionNotFound},
		{name: "wrong issuer precedes A-leg", input: func(in *app.BeginInput) {
			in.Principal.Issuer = "another-issuer"
			in.Session.ALegID = "wrong-a-leg"
		}, wantErr: domain.ErrOwnerMismatch},
		{name: "wrong tenant", input: func(in *app.BeginInput) { in.Principal.Tenant = "another-tenant" }, wantErr: domain.ErrOwnerMismatch},
		{name: "stored principal mismatch", record: func(rec *domain.Record) { rec.Owner.ID = "another-principal" }, wantErr: domain.ErrOwnerMismatch},
		{name: "session hint precedes owner", input: func(in *app.BeginInput) {
			in.Session.SessionID = "wrong-session"
			in.Principal.Tenant = "another-tenant"
		}, wantErr: domain.ErrInvalidResumeToken},
		{name: "A-leg precedes workspace", input: func(in *app.BeginInput) {
			in.Session.ALegID = "wrong-a-leg"
			in.WorkspaceMatchRequired = true
		}, wantErr: domain.ErrSessionNotFound},
		{name: "required workspace precedes mismatch and quarantine", input: func(in *app.BeginInput) { in.WorkspaceMatchRequired = true }, record: func(rec *domain.Record) {
			rec.Workspace.ID = "locked-workspace"
			rec.Status = domain.SessionStatusQuarantined
		}, wantErr: domain.ErrPolicyUnavailable},
		{name: "workspace precedes quarantine", record: func(rec *domain.Record) {
			rec.Workspace.ID = "locked-workspace"
			rec.Status = domain.SessionStatusQuarantined
		}, wantErr: domain.ErrWorkspaceDenied},
		{name: "trimmed matching workspace", record: func(rec *domain.Record) { rec.Workspace.ID = " workspace " }, input: func(in *app.BeginInput) { in.Workspace.ID = "workspace" }},
		{name: "quarantine precedes eligibility", record: func(rec *domain.Record) {
			rec.Status = domain.SessionStatusQuarantined
			rec.ResumeEligible = false
		}, wantErr: domain.ErrSessionQuarantined},
		{name: "ineligible", record: func(rec *domain.Record) { rec.ResumeEligible = false }, wantErr: domain.ErrResumeExpired},
		{name: "at resume window", input: func(in *app.BeginInput) { in.Now = time.Unix(500, 0).Add(time.Hour) }},
		{name: "past resume window", input: func(in *app.BeginInput) { in.Now = time.Unix(500, 0).Add(time.Hour + time.Nanosecond) }, wantErr: domain.ErrResumeExpired},
		{name: "unbounded window", config: func(cfg *app.ManagerConfig) { cfg.ResumeWindow = 0 }, input: func(in *app.BeginInput) { in.Now = time.Unix(1_000_000, 0) }},
		{name: "negative window", config: func(cfg *app.ManagerConfig) { cfg.ResumeWindow = -time.Second }, input: func(in *app.BeginInput) { in.Now = time.Unix(1_000_000, 0) }},
		{name: "changed client hint", input: func(in *app.BeginInput) { in.Session.ClientSessionID = "changed-hint" }, wantErr: domain.ErrSessionNotFound},
		{name: "changed message digest", input: func(in *app.BeginInput) { in.FirstMessageDigest = "synthetic-digest" }, wantErr: domain.ErrSessionNotFound},
		{name: "principal-only binding", config: func(cfg *app.ManagerConfig) { cfg.ResumeFingerprintPrincipalOnly = true }, input: func(in *app.BeginInput) {
			in.Session.ClientSessionID = "changed-hint"
			in.ClientHints.AgentIdentityDigest = "changed-agent"
			in.FirstMessageDigest = "synthetic-digest"
		}},
		{name: "missing token with hints", input: func(in *app.BeginInput) { in.Session.ResumeToken = "" }, noRead: true, newSession: true},
		{name: "blank token with hints", input: func(in *app.BeginInput) { in.Session.ResumeToken = " \t\n" }, noRead: true, newSession: true},
		{name: "missing principal", input: func(in *app.BeginInput) { in.Principal.ID = "" }, noRead: true, wantErr: domain.ErrMissingPrincipal},
		{name: "whitespace principal follows existing presence rule", input: func(in *app.BeginInput) { in.Principal.ID = " \t" }, wantErr: domain.ErrSessionNotFound},
		{name: "canceled context", canceled: true, noRead: true, wantErr: context.Canceled},
		{name: "read failure precedes session hint", loadErr: loadErr, input: func(in *app.BeginInput) { in.Session.SessionID = "wrong-session" }, wantErr: loadErr},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := t.Context()
			key := testFingerprintKey(t)
			st := memory.New(memory.Options{SimulateDurable: true})
			lin := b2bualineage.New(testB2BUA(t))
			cfg := app.ManagerConfig{FingerprintKey: key, StoreDurable: true, ResumeWindow: time.Hour}
			if tt.config != nil {
				tt.config(&cfg)
			}
			seed := testManager(t, st, lin, cfg)
			in := app.BeginInput{
				Now:          time.Unix(500, 0),
				Principal:    domain.PrincipalRef{ID: "local-dev", Issuer: "aip-localhost"},
				Session:      app.SessionWire{ClientSessionID: "capacity-worker-00-e00-g000"},
				ClientHints:  domain.ClientHints{ClientSessionID: "capacity-worker-00-e00-g000"},
				GlobalPolicy: app.DefaultGlobalPolicy(),
			}
			created, err := seed.BeginTurn(ctx, in)
			if err != nil {
				t.Fatal(err)
			}
			before, err := st.LoadByID(ctx, created.Record.SessionID)
			if err != nil {
				t.Fatal(err)
			}
			in.Now = in.Now.Add(time.Second)
			in.Session.SessionID = string(created.Record.SessionID)
			in.Session.ResumeToken = string(created.Response.ResumeToken)
			if tt.input != nil {
				tt.input(&in)
			}
			if in.Session.ALegID == "use-stored-a-leg" {
				in.Session.ALegID = before.ALegID
			}
			if tt.canceled {
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				cancel()
			}
			readOnly := &resumeReadOnlyStore{reader: st, adjust: tt.record, err: tt.loadErr}
			probe, err := app.NewManager(readOnly, resumeNoGenerator{}, resumeNoLineage{}, cfg)
			if err != nil {
				t.Fatal(err)
			}
			wantOK := tt.wantErr == nil && !tt.newSession
			for range 2 {
				rec, ok := probe.CheckResumeEligibility(ctx, in)
				if ok != wantOK {
					t.Fatalf("eligibility = %v, want %v", ok, wantOK)
				}
				want := domain.Record{}
				if wantOK {
					want = before
					if tt.record != nil {
						tt.record(&want)
					}
				}
				if !reflect.DeepEqual(rec, want) {
					t.Fatal("probe must return the entire validated record on hit and a zero record on miss")
				}
			}
			wantReads := 2
			if tt.noRead {
				wantReads = 0
			}
			if readOnly.reads != wantReads {
				t.Fatalf("fingerprint reads = %d, want %d", readOnly.reads, wantReads)
			}
			after, err := st.LoadByID(t.Context(), before.SessionID)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("probe changed stored state: %v", err)
			}

			authority := testManager(t, &resumeReadOnlyStore{Store: st, reader: st, adjust: tt.record, err: tt.loadErr}, lin, cfg)
			got, err := authority.BeginTurn(ctx, in)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("BeginTurn error = %v, want %v", err, tt.wantErr)
			}
			if err == nil {
				if got.IsNew != tt.newSession || got.TurnID == "" {
					t.Fatal("ordinary turn must retain new/resume classification and issue a turn ID")
				}
				if !tt.newSession {
					want := before
					if tt.record != nil {
						tt.record(&want)
					}
					if !reflect.DeepEqual(got.Record, want) {
						t.Fatal("ordinary resume returned different authority state")
					}
					touched, err := st.LoadByID(t.Context(), before.SessionID)
					if err != nil || !touched.LastActivityAt.Equal(in.Now) || touched.LastActivitySource != domain.ActivityClientRequest {
						t.Fatalf("ordinary resume must still touch activity: %v", err)
					}
				}
			}
		})
	}
}

func TestManager_CheckResumeEligibility_DoesNotAuthorizeLaterTurn(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	key := testFingerprintKey(t)
	st := memory.New(memory.Options{})
	lin := b2bualineage.New(testB2BUA(t))
	owner := domain.PrincipalRef{ID: "synthetic-owner"}
	sid, token := seedSession(ctx, t, st, lin, key, owner, domain.WorkspaceRef{}, time.Time{}, app.DefaultGlobalPolicy())
	in := app.BeginInput{Now: time.Unix(501, 0), Principal: owner, Session: app.SessionWire{SessionID: string(sid), ResumeToken: string(token)}}
	m := testManager(t, st, lin, app.ManagerConfig{FingerprintKey: key})
	if _, ok := m.CheckResumeEligibility(ctx, in); !ok {
		t.Fatal("expected eligible resume before quarantine")
	}
	if err := st.Quarantine(ctx, domain.QuarantineInput{SessionID: sid, TurnID: "synthetic-turn", EventID: "synthetic-event", ReasonCode: "synthetic-revocation", At: in.Now}); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.CheckResumeEligibility(ctx, in); ok {
		t.Fatal("a previous probe must not bypass current quarantine")
	}
	if _, err := m.BeginTurn(ctx, in); !errors.Is(err, domain.ErrSessionQuarantined) {
		t.Fatalf("ordinary turn must check current authority again, got %v", err)
	}
}

func TestManager_CheckResumeEligibility_DoesNotRunMandatoryReadiness(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	key := testFingerprintKey(t)
	st := memory.New(memory.Options{})
	lin := b2bualineage.New(testB2BUA(t))
	sid, token := seedSession(ctx, t, st, lin, key, domain.PrincipalRef{ID: "synthetic-owner"}, domain.WorkspaceRef{}, time.Time{}, app.DefaultGlobalPolicy())
	in := app.BeginInput{Now: time.Unix(501, 0), Principal: domain.PrincipalRef{ID: "synthetic-owner"}, Session: app.SessionWire{SessionID: string(sid), ResumeToken: string(token)}}
	m := testManager(t, st, lin, app.ManagerConfig{FingerprintKey: key, RequireDurableStore: true})
	if _, ok := m.CheckResumeEligibility(ctx, in); !ok {
		t.Fatal("readiness is not a resume eligibility predicate")
	}
	if _, err := m.BeginTurn(ctx, in); !errors.Is(err, domain.ErrStorageUnavailable) {
		t.Fatalf("ordinary turn must retain mandatory readiness, got %v", err)
	}
}
