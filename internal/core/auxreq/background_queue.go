package auxreq

// backgroundQueue is the scheduler's FIFO under BackgroundScheduler.mu.
type backgroundQueue struct {
	head, tail *backgroundJob
	size       int
}

func (q *backgroundQueue) push(job *backgroundJob) {
	job.queuePrev = q.tail
	if q.tail == nil {
		q.head = job
	} else {
		q.tail.queueNext = job
	}
	q.tail = job
	q.size++
}

func (q *backgroundQueue) remove(job *backgroundJob) bool {
	if job.queuePrev == nil {
		if q.head != job {
			return false
		}
		q.head = job.queueNext
	} else {
		job.queuePrev.queueNext = job.queueNext
	}
	if job.queueNext == nil {
		q.tail = job.queuePrev
	} else {
		job.queueNext.queuePrev = job.queuePrev
	}
	job.queuePrev, job.queueNext = nil, nil
	q.size--
	return true
}
