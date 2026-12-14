---- MODULE RetryIdempotency_TTrace_1797260656 ----
EXTENDS Sequences, TLCExt, Toolbox, Naturals, TLC, RetryIdempotency

_expression ==
    LET RetryIdempotency_TEExpression == INSTANCE RetryIdempotency_TEExpression
    IN RetryIdempotency_TEExpression!expression
----

_trace ==
    LET RetryIdempotency_TETrace == INSTANCE RetryIdempotency_TETrace
    IN RetryIdempotency_TETrace!trace
----

_inv ==
    ~(
        TLCGet("level") = Len(_TETrace)
        /\
        result = ("pending")
        /\
        method = ("POST")
        /\
        stage = ("committed")
        /\
        commits = (2)
        /\
        history = (<<"timeoutAfterCommit">>)
        /\
        attempt = (2)
        /\
        outcome = ("timeoutAfterCommit")
        /\
        replayed = (FALSE)
    )
----

_init ==
    /\ result = _TETrace[1].result
    /\ history = _TETrace[1].history
    /\ outcome = _TETrace[1].outcome
    /\ attempt = _TETrace[1].attempt
    /\ commits = _TETrace[1].commits
    /\ method = _TETrace[1].method
    /\ replayed = _TETrace[1].replayed
    /\ stage = _TETrace[1].stage
----

_next ==
    /\ \E i,j \in DOMAIN _TETrace:
        /\ \/ /\ j = i + 1
              /\ i = TLCGet("level")
        /\ result  = _TETrace[i].result
        /\ result' = _TETrace[j].result
        /\ history  = _TETrace[i].history
        /\ history' = _TETrace[j].history
        /\ outcome  = _TETrace[i].outcome
        /\ outcome' = _TETrace[j].outcome
        /\ attempt  = _TETrace[i].attempt
        /\ attempt' = _TETrace[j].attempt
        /\ commits  = _TETrace[i].commits
        /\ commits' = _TETrace[j].commits
        /\ method  = _TETrace[i].method
        /\ method' = _TETrace[j].method
        /\ replayed  = _TETrace[i].replayed
        /\ replayed' = _TETrace[j].replayed
        /\ stage  = _TETrace[i].stage
        /\ stage' = _TETrace[j].stage

\* Uncomment the ASSUME below to write the states of the error trace
\* to the given file in Json format. Note that you can pass any tuple
\* to `JsonSerialize`. For example, a sub-sequence of _TETrace.
    \* ASSUME
    \*     LET J == INSTANCE Json
    \*         IN J!JsonSerialize("RetryIdempotency_TTrace_1797260656.json", _TETrace)

=============================================================================

 Note that you can extract this module `RetryIdempotency_TEExpression`
  to a dedicated file to reuse `expression` (the module in the 
  dedicated `RetryIdempotency_TEExpression.tla` file takes precedence 
  over the module `RetryIdempotency_TEExpression` below).

---- MODULE RetryIdempotency_TEExpression ----
EXTENDS Sequences, TLCExt, Toolbox, Naturals, TLC, RetryIdempotency

expression == 
    [
        \* To hide variables of the `RetryIdempotency` spec from the error trace,
        \* remove the variables below.  The trace will be written in the order
        \* of the fields of this record.
        result |-> result
        ,history |-> history
        ,outcome |-> outcome
        ,attempt |-> attempt
        ,commits |-> commits
        ,method |-> method
        ,replayed |-> replayed
        ,stage |-> stage
        
        \* Put additional constant-, state-, and action-level expressions here:
        \* ,_stateNumber |-> _TEPosition
        \* ,_resultUnchanged |-> result = result'
        
        \* Format the `result` variable as Json value.
        \* ,_resultJson |->
        \*     LET J == INSTANCE Json
        \*     IN J!ToJson(result)
        
        \* Lastly, you may build expressions over arbitrary sets of states by
        \* leveraging the _TETrace operator.  For example, this is how to
        \* count the number of times a spec variable changed up to the current
        \* state in the trace.
        \* ,_resultModCount |->
        \*     LET F[s \in DOMAIN _TETrace] ==
        \*         IF s = 1 THEN 0
        \*         ELSE IF _TETrace[s].result # _TETrace[s-1].result
        \*             THEN 1 + F[s-1] ELSE F[s-1]
        \*     IN F[_TEPosition - 1]
    ]

=============================================================================



Parsing and semantic processing can take forever if the trace below is long.
 In this case, it is advised to uncomment the module below to deserialize the
 trace from a generated binary file.

\*
\*---- MODULE RetryIdempotency_TETrace ----
\*EXTENDS IOUtils, TLC, RetryIdempotency
\*
\*trace == IODeserialize("RetryIdempotency_TTrace_1797260656.bin", TRUE)
\*
\*=============================================================================
\*

---- MODULE RetryIdempotency_TETrace ----
EXTENDS TLC, RetryIdempotency

trace == 
    <<
    ([result |-> "pending",method |-> "POST",stage |-> "idle",commits |-> 0,history |-> <<>>,attempt |-> 0,outcome |-> "none",replayed |-> FALSE]),
    ([result |-> "pending",method |-> "POST",stage |-> "connecting",commits |-> 0,history |-> <<>>,attempt |-> 1,outcome |-> "none",replayed |-> FALSE]),
    ([result |-> "pending",method |-> "POST",stage |-> "sent",commits |-> 0,history |-> <<>>,attempt |-> 1,outcome |-> "none",replayed |-> FALSE]),
    ([result |-> "pending",method |-> "POST",stage |-> "received",commits |-> 0,history |-> <<>>,attempt |-> 1,outcome |-> "none",replayed |-> FALSE]),
    ([result |-> "pending",method |-> "POST",stage |-> "committed",commits |-> 1,history |-> <<>>,attempt |-> 1,outcome |-> "none",replayed |-> FALSE]),
    ([result |-> "pending",method |-> "POST",stage |-> "outcome",commits |-> 1,history |-> <<"timeoutAfterCommit">>,attempt |-> 1,outcome |-> "timeoutAfterCommit",replayed |-> FALSE]),
    ([result |-> "pending",method |-> "POST",stage |-> "connecting",commits |-> 1,history |-> <<"timeoutAfterCommit">>,attempt |-> 2,outcome |-> "timeoutAfterCommit",replayed |-> FALSE]),
    ([result |-> "pending",method |-> "POST",stage |-> "sent",commits |-> 1,history |-> <<"timeoutAfterCommit">>,attempt |-> 2,outcome |-> "timeoutAfterCommit",replayed |-> FALSE]),
    ([result |-> "pending",method |-> "POST",stage |-> "received",commits |-> 1,history |-> <<"timeoutAfterCommit">>,attempt |-> 2,outcome |-> "timeoutAfterCommit",replayed |-> FALSE]),
    ([result |-> "pending",method |-> "POST",stage |-> "committed",commits |-> 2,history |-> <<"timeoutAfterCommit">>,attempt |-> 2,outcome |-> "timeoutAfterCommit",replayed |-> FALSE])
    >>
----


=============================================================================

---- CONFIG RetryIdempotency_TTrace_1797260656 ----
CONSTANTS
    MaxAttempts = 3
    Methods = { "POST" }
    GatewayPolicy = "retryPostOnTimeout"
    TransportReplays = FALSE

INVARIANT
    _inv

CHECK_DEADLOCK
    \* CHECK_DEADLOCK off because of PROPERTY or INVARIANT above.
    FALSE

INIT
    _init

NEXT
    _next

CONSTANT
    _TETrace <- _trace

ALIAS
    _expression
=============================================================================
\* Generated on Mon Dec 14 15:04:17 UTC 2026