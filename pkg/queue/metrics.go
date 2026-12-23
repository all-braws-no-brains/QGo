package queue

// Observer receives queue and worker lifecycle events. Implementations must
// be concurrency-safe and should return quickly; callbacks are synchronous.
type Observer[T any] interface {
	Enqueued(job Job[T], depth int)
	Dequeued(job Job[T], depth int)
	Succeeded(job Job[T], attempts int)
	Retried(job Job[T], attempts int, err error)
	DeadLettered(entry DeadLetter[T])
	DepthChanged(depth int)
}

// ObserverFuncs adapts optional callbacks to Observer.
type ObserverFuncs[T any] struct {
	EnqueuedFunc     func(Job[T], int)
	DequeuedFunc     func(Job[T], int)
	SucceededFunc    func(Job[T], int)
	RetriedFunc      func(Job[T], int, error)
	DeadLetteredFunc func(DeadLetter[T])
	DepthChangedFunc func(int)
}

func (o ObserverFuncs[T]) Enqueued(j Job[T], depth int) {
	if o.EnqueuedFunc != nil {
		o.EnqueuedFunc(j, depth)
	}
}
func (o ObserverFuncs[T]) Dequeued(j Job[T], depth int) {
	if o.DequeuedFunc != nil {
		o.DequeuedFunc(j, depth)
	}
}
func (o ObserverFuncs[T]) Succeeded(j Job[T], attempts int) {
	if o.SucceededFunc != nil {
		o.SucceededFunc(j, attempts)
	}
}
func (o ObserverFuncs[T]) Retried(j Job[T], attempts int, err error) {
	if o.RetriedFunc != nil {
		o.RetriedFunc(j, attempts, err)
	}
}
func (o ObserverFuncs[T]) DeadLettered(entry DeadLetter[T]) {
	if o.DeadLetteredFunc != nil {
		o.DeadLetteredFunc(entry)
	}
}
func (o ObserverFuncs[T]) DepthChanged(depth int) {
	if o.DepthChangedFunc != nil {
		o.DepthChangedFunc(depth)
	}
}
