package outbound

import (
	"context"

	"github.com/xtls/xray-core/common"
	"github.com/xtls/xray-core/common/buf"
	"github.com/xtls/xray-core/common/serial"
)

// Handler is the interface for handlers that process outbound connections.
//
// xray:api:stable
type Handler interface {
	common.Runnable
	Tag() string
	Dispatch(ctx context.Context, link *buf.Link)
	SenderSettings() *serial.TypedMessage
	ProxySettings() *serial.TypedMessage
}

// Manager selects, looks up, and manages outbound handlers.
type Manager interface {
	Select(selectors []string) []string
	GetHandler(tag string) Handler
	GetDefaultHandler() Handler
	ListHandlers(context.Context) []Handler
	AddHandler(context.Context, Handler) error
	RemoveHandler(context.Context, string) error
}

type managerContextKey struct{}

// ContextWithManager attaches an outbound Manager to ctx for internal callers
// that cannot import the runtime package without creating a dependency cycle.
func ContextWithManager(ctx context.Context, manager Manager) context.Context {
	return context.WithValue(ctx, managerContextKey{}, manager)
}

// ManagerFromContext retrieves the outbound Manager attached to ctx, if any.
func ManagerFromContext(ctx context.Context) Manager {
	if ctx == nil {
		return nil
	}
	manager, _ := ctx.Value(managerContextKey{}).(Manager)
	return manager
}
