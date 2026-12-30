// Package managedloop is the EXPERIMENTAL managed loop of issue #337: agents
// that run on a server and continue after a restart.
//
// ManagedLoop is the settled interface. A caller sends a Request for a run and
// gets a Response when the agent has finished or needs the caller. Server is
// the first implementation. It runs plain agents (agent.UnifiedAgent) and
// keeps each session as one append-only log in a Store. The log is the only
// state that has to survive: an agent's context, plan and permission grants
// are rebuilt from it, and so is everything a Response says.
//
// Invariants:
//
//  1. The same run key always means the same run. An ended run never runs
//     again.
//  2. A session does one run at a time, in the order in which the runs came.
//     Only an input with Request.Steer can be taken earlier.
//  3. One Server owns a session's log. The Store refuses a line of an older
//     owner, and a Server whose line was refused stops working on the session.
//  4. A tool call never starts twice. Its start is in the log before the tool
//     runs; a started call without a result becomes "outcome unknown".
//  5. Input that another run took is in the conversation at the place where
//     the taken run's end entry is. That one line records the take, so a
//     crash cannot lose or repeat it.
//
// Server trusts its callers. Guard adds the access rules for callers that a
// connection layer has signed in.
//
// See docs/managed-loop.md for the parts of the contract that this version
// does not implement yet.
package managedloop
