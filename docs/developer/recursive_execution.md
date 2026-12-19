# Recursive execution

A host can lower an anchor term and a recursive term to Omni plans. The host
still owns SQL parsing, type coercion, and equality semantics.

1. Call `NewRecursivePlan` with an anchor plan, a step builder, and explicit
   row and iteration limits. The step receives the previous iteration's
   accepted rows. An empty frontier ends the evaluation. Reaching a limit
   before that point returns an error. `MaxRequests` and `MaxDuration` are
   optional; zero means no limit. `MaxRequests` counts every request attempt
   the anchor and the steps make, retries and extra pages included, as each
   passes `CheckTransport`. The main query's requests are not counted.
   `MaxDuration` bounds the recursion's wall time, including any time a
   streaming main plan holds it back. Going over either limit cancels the work
   in progress, waits for it, and returns the limit error.
2. For bag semantics, pass a nil `distinctKey` callback. For set semantics, supply a
   canonical key over the projected columns using the host's equality rules.
   Omni eliminates duplicate keys across the anchor and all iterations.
3. Keep the whole-frontier step for terms that need to see rows together.
   Set `PerRow` when evaluating over the entire frontier is equivalent to
   evaluating each row independently and taking the union of the results.
   `Parallelism` bounds concurrent step cursors. Each subplan can also use
   normal System G scheduling internally.
4. Call `WithQuery` to bind the recursive result as a read-only relation in the
   main plan. Use the relation in the normal query resolver or graph planner.
   The main plan opens during recursion by default. Its single scan receives
   rows as they arrive and applies backpressure to the producer. Streaming
   recursive plans default to one row of read-ahead per stage. Set
   `RecursiveQueryOptions.RowsAhead` to change that default. Set
   `Materialize` if the main plan needs repeated scans or must wait for
   recursion to succeed before starting work.

Each open has its own working frontier and, for UNION, a duplicate set.
Columns must contain immutable values. Streaming UNION ALL retains the
working frontiers and in-flight rows. UNION also retains distinct keys across
iterations. Materialization retains the entire result. The row limit counts
candidates, including duplicates.
Parallel partitions have no defined output order. A failed recursion can
leave partial output in streaming mode. Close cancels remaining work and
waits for recursive cursors to finish. Child plans retain their usual access,
journal, and effect rules.

StackQL SQL syntax and its session settings belong to the host integration.

## Profiling recursive memory

Build the test binary with `go test -c -o /tmp/omni-recursive.test ./pkg/omnisdk`.
On macOS, run `/usr/bin/time -l /tmp/omni-recursive.test -test.v -test.run 'TestRecursiveQueryWorkingSetHeap/materialize=false'`
and read maximum resident set size and peak memory footprint in bytes. On Linux, use GNU `/usr/bin/time -v`
with the same test arguments and read maximum resident set size in KiB.
Timing the binary directly excludes the Go build.

The test samples Go's `/gc/heap/live:bytes` after collection. Compare the
pre-query baseline, the peaks in each half of the result, and the sample
after cursor close. The heap should grow as the first frontiers fill, stay
in the same range while the second half emits rows, then shrink after close.
Subtract the baseline from the largest sample and divide by the largest
expanded page’s payload bytes. The streaming test caps this ratio at eight and
uses materialization as a full-retention control.
