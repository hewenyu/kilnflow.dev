package runnerapi

import (
	"context"
	"errors"
	"net/http"

	"connectrpc.com/connect"

	runnerv1 "github.com/hewenyu/kilnflow.dev/gen/go/kiln/runner/v1"
	"github.com/hewenyu/kilnflow.dev/internal/rpcerr"
)

func orEmpty(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func (s *Service) Enroll(ctx context.Context, req *connect.Request[runnerv1.EnrollRequest]) (*connect.Response[runnerv1.EnrollResponse], error) {
	m := req.Msg
	res, err := s.enrollCI(ctx, m)
	if IsRejection(err) {
		return nil, connect.NewError(connect.CodePermissionDenied, err)
	}
	if err != nil {
		return nil, err
	}
	s.log.Info("Runner 已注册", "name", m.Name, "id", res.runnerID, "pool", res.pool, "kind", res.kind, "ephemeral", res.ephemeral, "spot", res.spot)
	return connect.NewResponse(&runnerv1.EnrollResponse{
		RunnerId:                res.runnerID,
		Pool:                    res.pool,
		Kind:                    res.kind,
		Ephemeral:               res.ephemeral,
		Spot:                    res.spot,
		IdleTimeoutSeconds:      res.idleTimeoutSeconds,
		FirstIdleTimeoutSeconds: res.firstIdleTimeoutSeconds,
		MaxLifetimeSeconds:      res.maxLifetimeSeconds,
	}), nil
}

func (s *Service) Authenticate(ctx context.Context, req *connect.Request[runnerv1.AuthenticateRequest]) (*connect.Response[runnerv1.AuthenticateResponse], error) {
	m := req.Msg
	tok, exp, err := s.authenticateRunner(ctx, m.RunnerId, m.Timestamp, m.Nonce, m.Signature)
	switch {
	case errors.Is(err, ErrRevoked):
		return nil, rpcerr.RunnerRevoked()
	case IsRejection(err):
		return nil, connect.NewError(connect.CodeUnauthenticated, err)
	case err != nil:
		return nil, err
	}
	return connect.NewResponse(&runnerv1.AuthenticateResponse{AccessToken: tok, ExpiresAt: exp.Unix()}), nil
}

func (s *Service) authorize(ctx context.Context, h interface{ Header() http.Header }) (int64, error) {
	return s.authorizeHeader(ctx, h.Header())
}
