-------------------------- MODULE RetryIdempotency --------------------------
(***************************************************************************)
(* Retry policy of GatewayKit's per-route retry loop, written from the     *)
(* requirements only (not from the implementation).                        *)
(*                                                                         *)
(* One client request enters the gateway. The gateway makes up to          *)
(* MaxAttempts attempts to the upstream. Each attempt moves through these   *)
(* stages:                                                                 *)
(*                                                                         *)
(*   connecting --(ConnectFail)--------------------------> outcome         *)
(*   connecting --(Send)--> sent                                           *)
(*   sent --(TimeoutBeforeReceive)------------------------> outcome        *)
(*   sent --(UpstreamReceive)--> received                                  *)
(*   received --(Respond503)------------------------------> outcome        *)
(*   received --(UpstreamCommit)--> committed                              *)
(*   committed --(RespondOK | DropAfterCommit | TimeoutAfterCommit)--> outcome *)
(*                                                                         *)
(* At "outcome" either the gateway decides (retry, or finish), or, when     *)
(* TransportReplays is TRUE and the connection dropped after sending, Go's  *)
(* HTTP transport resends the same attempt on its own (TransportReplay).    *)
(*                                                                         *)
(* The method is chosen nondeterministically from the constant Methods so   *)
(* one run covers idempotent and non-idempotent requests; AtMostOneCommit   *)
(* constrains only the POST behaviors.                                     *)
(***************************************************************************)
EXTENDS Naturals, Sequences

CONSTANTS
    MaxAttempts,      \* the route's `attempts` setting
    Methods,          \* HTTP methods the client may use (chosen in Init)
    GatewayPolicy,    \* "correct" or the deliberately broken "retryPostOnTimeout"
    TransportReplays  \* environment fact: Go's transport may resend on its own

ASSUME MaxAttempts \in Nat \ {0}
ASSUME Methods \subseteq {"GET", "PUT", "DELETE", "POST"} /\ Methods # {}
ASSUME GatewayPolicy \in {"correct", "retryPostOnTimeout"}
ASSUME TransportReplays \in BOOLEAN

IdempotentMethods == {"GET", "PUT", "DELETE"}

\* Every way an attempt can end (requirement bullet 2).
Outcomes == {
    "connFail",            \* request never reached the upstream
    "timeoutBefore",       \* timed out before the upstream received it
    "status503",           \* upstream answered with a retryable 503 (no write)
    "ok",                  \* upstream committed and answered OK
    "dropAfterCommit",     \* upstream committed, then the connection dropped
    "timeoutAfterCommit"   \* upstream committed, then the gateway timed out
}

Stages == {"idle", "connecting", "sent", "received", "committed", "outcome", "done"}

VARIABLES
    method,    \* HTTP method of this client request (fixed after Init)
    stage,     \* where the current attempt is
    attempt,   \* number of attempts the gateway has started (0..MaxAttempts)
    commits,   \* number of times the upstream performed the write
    outcome,   \* how the most recent (sub)attempt ended
    replayed,  \* has the transport already replayed the current attempt?
    result,    \* what the client finally gets
    history    \* log of attempt outcomes, including transport replays

vars == <<method, stage, attempt, commits, outcome, replayed, result, history>>

TypeOK ==
    /\ method \in Methods
    /\ stage \in Stages
    /\ attempt \in 0..MaxAttempts
    \* each gateway attempt can commit at most twice (original + one replay)
    /\ commits \in 0..(2 * MaxAttempts)
    /\ outcome \in Outcomes \cup {"none"}
    /\ replayed \in BOOLEAN
    /\ result \in {"pending", "ok", "error"}
    /\ history \in Seq(Outcomes \cup {"transportReplay"})
    /\ Len(history) <= 2 * MaxAttempts + MaxAttempts

(***************************************************************************)
(* Retry policy (requirement bullet 3).                                    *)
(*  - GET/PUT/DELETE: retry after connection failure, any timeout, a        *)
(*    dropped connection, or a retryable status.                           *)
(*  - POST: retry ONLY if the request never reached the upstream           *)
(*    (connection failure).                                                *)
(*  - "retryPostOnTimeout" (broken): POST is also retried after timeouts.  *)
(***************************************************************************)
Retryable(o) ==
    IF method \in IdempotentMethods
    THEN o \in {"connFail", "timeoutBefore", "timeoutAfterCommit",
                "dropAfterCommit", "status503"}
    ELSE IF GatewayPolicy = "correct"
         THEN o = "connFail"
         ELSE o \in {"connFail", "timeoutBefore", "timeoutAfterCommit"}

Init ==
    /\ method \in Methods
    /\ stage = "idle"
    /\ attempt = 0
    /\ commits = 0
    /\ outcome = "none"
    /\ replayed = FALSE
    /\ result = "pending"
    /\ history = <<>>

\* The client's request arrives; the gateway starts attempt 1.
ClientRequest ==
    /\ stage = "idle"
    /\ stage' = "connecting"
    /\ attempt' = 1
    /\ UNCHANGED <<commits, outcome, replayed, result, history>>

\* Helper: an attempt ends with outcome o.
Finish(o) ==
    /\ stage' = "outcome"
    /\ outcome' = o
    /\ history' = Append(history, o)

\* "fail to connect (request never reached the upstream)"
ConnectFail ==
    /\ stage = "connecting"
    /\ Finish("connFail")
    /\ UNCHANGED <<attempt, commits, replayed, result>>

\* Connection established; request bytes written.
Send ==
    /\ stage = "connecting"
    /\ stage' = "sent"
    /\ UNCHANGED <<attempt, commits, outcome, replayed, result, history>>

\* "time out before the upstream received it"
TimeoutBeforeReceive ==
    /\ stage = "sent"
    /\ Finish("timeoutBefore")
    /\ UNCHANGED <<attempt, commits, replayed, result>>

UpstreamReceive ==
    /\ stage = "sent"
    /\ stage' = "received"
    /\ UNCHANGED <<attempt, commits, outcome, replayed, result, history>>

\* "succeed with a response (... a retryable 503)": upstream did not write.
Respond503 ==
    /\ stage = "received"
    /\ Finish("status503")
    /\ UNCHANGED <<attempt, commits, replayed, result>>

\* "reach the upstream and be committed (the upstream performs the write)"
UpstreamCommit ==
    /\ stage = "received"
    /\ stage' = "committed"
    /\ commits' = commits + 1
    /\ UNCHANGED <<attempt, outcome, replayed, result, history>>

\* "succeed with a response (status ok ...)"
RespondOK ==
    /\ stage = "committed"
    /\ Finish("ok")
    /\ UNCHANGED <<attempt, commits, replayed, result>>

\* "... committed and then the connection drops before the response returns"
DropAfterCommit ==
    /\ stage = "committed"
    /\ Finish("dropAfterCommit")
    /\ UNCHANGED <<attempt, commits, replayed, result>>

\* "time out after the upstream committed"
TimeoutAfterCommit ==
    /\ stage = "committed"
    /\ Finish("timeoutAfterCommit")
    /\ UNCHANGED <<attempt, commits, replayed, result>>

(***************************************************************************)
(* Environment fact (requirement bullet 4): Go's transport, on a reused     *)
(* pooled connection that drops before the response, may silently resend   *)
(* the same request -- even a POST without a body that carries an          *)
(* Idempotency-Key. This is outside the gateway's policy: the gateway does *)
(* not see it, the attempt counter does not change, and Retryable is not   *)
(* consulted. Bounded to one replay per gateway attempt.                   *)
(***************************************************************************)
TransportReplay ==
    /\ TransportReplays
    /\ stage = "outcome"
    /\ outcome = "dropAfterCommit"
    /\ ~replayed
    /\ stage' = "sent"
    /\ replayed' = TRUE
    /\ history' = Append(history, "transportReplay")
    /\ UNCHANGED <<attempt, commits, outcome, result>>

\* The gateway's retry loop sees the outcome and starts another attempt.
GatewayRetry ==
    /\ stage = "outcome"
    /\ Retryable(outcome)
    /\ attempt < MaxAttempts
    /\ stage' = "connecting"
    /\ attempt' = attempt + 1
    /\ replayed' = FALSE
    /\ UNCHANGED <<commits, outcome, result, history>>

\* The gateway stops: success, non-retryable outcome, or attempts exhausted.
GatewayFinish ==
    /\ stage = "outcome"
    /\ (outcome = "ok" \/ ~Retryable(outcome) \/ attempt = MaxAttempts)
    /\ stage' = "done"
    /\ result' = IF outcome = "ok" THEN "ok" ELSE "error"
    /\ UNCHANGED <<attempt, commits, outcome, replayed, history>>

\* The method never changes after Init.
Next ==
    /\ UNCHANGED method
    /\ \/ ClientRequest
       \/ ConnectFail \/ Send
       \/ TimeoutBeforeReceive \/ UpstreamReceive
       \/ Respond503 \/ UpstreamCommit
       \/ RespondOK \/ DropAfterCommit \/ TimeoutAfterCommit
       \/ TransportReplay
       \/ GatewayRetry \/ GatewayFinish

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
(* Safety: for a POST the upstream performs the write at most once.        *)
AtMostOneCommit == method = "POST" => commits <= 1

-----------------------------------------------------------------------------
(* Reachability witnesses. These MUST be violated; a violation proves the  *)
(* model actually reaches the interesting states.                          *)
NoGatewayRetry == attempt <= 1
NoCommitThenDrop == outcome # "dropAfterCommit"
=============================================================================
