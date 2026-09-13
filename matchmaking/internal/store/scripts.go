package store

import "github.com/redis/go-redis/v9"

// leaseWorkScript finds the oldest due hex and extends its lease in one
// atomic step (§6 step 1).
//
// Why atomic: between "find a due hex" and "push its next-due forward", a
// second worker could find the same hex and both would process it. The gap is
// milliseconds, but with many workers polling on a tick it is hit routinely.
//
// A dead worker's lease simply expires and another picks the hex up. That is
// what makes workers interchangeable and rules out region pinning.
//
// KEYS[1] = mm:work
// ARGV[1] = now (unix seconds)
// ARGV[2] = now + lease_ttl
// returns: hex string, or nil if nothing is due
var leaseWorkScript = redis.NewScript(`
	local due = redis.call('ZRANGEBYSCORE', KEYS[1], '-inf', ARGV[1], 'LIMIT', 0, 1)
	if #due == 0 then
		return false
	end
	redis.call('ZADD', KEYS[1], 'XX', ARGV[2], due[1])
	return due[1]
`)

// finishHexScript closes out a processed hex: deregister it if its queue is
// now empty, otherwise reschedule it for the next tick (§5, §6 step 9).
//
// Why atomic: this is the empty-queue race. A worker reads ZCARD == 0 and
// decides to ZREM the hex from the registry. Between those two commands a new
// user joins that hex. The ZREM lands, the hex vanishes from the registry, and
// that user waits forever because no worker will ever look at their queue
// again. Inside one script there is no between.
//
// CLUSTER NOTE: KEYS[1] and KEYS[2] must share a hash slot for this to run
// under Redis Cluster. They do not today. Cluster is deferred (§3); when it
// arrives, hash-tag the hex so the queue key and mm:work co-locate. This is
// the single place in the design that needs it.
//
// KEYS[1] = queue:h3:{res}:{hex}
// KEYS[2] = mm:work
// ARGV[1] = hex
// ARGV[2] = next due (unix seconds)
// returns: 0 if deregistered, 1 if rescheduled
var finishHexScript = redis.NewScript(`
	if redis.call('ZCARD', KEYS[1]) == 0 then
		redis.call('ZREM', KEYS[2], ARGV[1])
		return 0
	end
	redis.call('ZADD', KEYS[2], 'XX', ARGV[2], ARGV[1])
	return 1
`)
