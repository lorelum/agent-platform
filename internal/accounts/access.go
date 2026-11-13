package accounts

import "context"

// Access separates the real operator from the owner of a maintained worker.
// It is installed only after HTTP authentication and target authorization.
type Access struct {
	ActorID    string
	OwnerID    string
	Management bool
}
type accessKey struct{}

func WithAccess(ctx context.Context, access Access) context.Context {
	return context.WithValue(ctx, accessKey{}, access)
}
func RequestAccess(ctx context.Context) (Access, bool) {
	a, ok := ctx.Value(accessKey{}).(Access)
	return a, ok
}
func OwnerID(ctx context.Context) string {
	a, _ := RequestAccess(ctx)
	return a.OwnerID
}
func ActorID(ctx context.Context) string {
	if a, ok := RequestAccess(ctx); ok {
		return a.ActorID
	}
	return "system"
}
