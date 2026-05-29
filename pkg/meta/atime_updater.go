package meta

import (
	"sync"
	"time"
)

const atimeUpdateQueueSize = 1000000

type pendingAtimeUpdate struct {
	inode Ino
	attr  Attr
	ts    time.Time
}

type atimeUpdateQueue struct {
	sync.Mutex
	pending map[Ino]pendingAtimeUpdate
	ch      chan Ino
}

func newAtimeUpdateQueue() *atimeUpdateQueue {
	return &atimeUpdateQueue{
		pending: make(map[Ino]pendingAtimeUpdate),
		ch:      make(chan Ino, atimeUpdateQueueSize),
	}
}

// TODO: async atime may be persisted after a later utimensat
func (q *atimeUpdateQueue) enqueue(update pendingAtimeUpdate) {
	q.Lock()
	_, pending := q.pending[update.inode]
	q.pending[update.inode] = update
	q.Unlock()
	if pending {
		return
	}

	select {
	case q.ch <- update.inode:
	default:
		q.Lock()
		delete(q.pending, update.inode)
		q.Unlock()
		logger.Warnf("Atime update queue is full, dropping update for: %d", update.inode)
	}
}

func (q *atimeUpdateQueue) pop(inode Ino) (pendingAtimeUpdate, bool) {
	q.Lock()
	defer q.Unlock()
	update, ok := q.pending[inode]
	if ok {
		delete(q.pending, inode)
	}
	return update, ok
}

func (q *atimeUpdateQueue) flush(ctx Context, m *baseMeta) {
	defer m.sessWG.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case inode := <-q.ch:
			update, ok := q.pop(inode)
			if !ok {
				continue
			}
			updated, err := m.en.doTouchAtime(ctx, update.inode, &update.attr, update.ts)
			if updated {
				m.of.Update(update.inode, &update.attr)
			} else if err != nil {
				logger.Warnf("Update atime of inode %d: %s", update.inode, err)
			}
		}
	}
}
