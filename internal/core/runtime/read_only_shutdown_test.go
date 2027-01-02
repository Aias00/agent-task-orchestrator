package runtime

import "context"

// Mirror ServeExecutor's owner signal without opening the private launch pipe.
func WithExecutorShutdownForTest(ctx context.Context) context.Context {
	return context.WithValue(ctx, executorShutdownKey{}, ctx)
}
