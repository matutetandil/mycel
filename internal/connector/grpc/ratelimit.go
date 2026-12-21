package grpc

import (
	"context"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/matutetandil/mycel/v3/internal/ratelimit"
)

// SetRateLimiter sets the service-wide rate limiter (runtime.RateLimitRegistrar).
func (c *ServerConnector) SetRateLimiter(rl *ratelimit.Limiter) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.rateLimiter = rl
}

// rateLimitInterceptors count each unary call and each opened stream against
// the service-wide limit, ahead of authentication, the way the HTTP servers
// refuse a request before reading it. The caller is the peer's address, or a
// forwarded one from a trusted proxy; a header key_extractor reads metadata.
// exclude_paths match the full method name ("/pkg.Service/Method").
func rateLimitInterceptors(rl *ratelimit.Limiter) (grpc.UnaryServerInterceptor, grpc.StreamServerInterceptor) {
	allow := func(ctx context.Context, fullMethod string) error {
		if rl.Excluded(fullMethod) {
			return nil
		}
		remote := ""
		if p, ok := peer.FromContext(ctx); ok && p.Addr != nil {
			remote = p.Addr.String()
		}
		md, _ := metadata.FromIncomingContext(ctx)
		if !rl.AllowRequest(remote, md.Get) {
			return status.Error(codes.ResourceExhausted, "rate limit exceeded")
		}
		return nil
	}
	unary := func(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
		if err := allow(ctx, info.FullMethod); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}
	stream := func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		if err := allow(ss.Context(), info.FullMethod); err != nil {
			return err
		}
		return handler(srv, ss)
	}
	return unary, stream
}
