# Recursive execution

A host can lower an anchor term and a recursive term to Omni plans. The host
still owns SQL parsing, type coercion, and equality semantics.

1. Call `NewRecursivePlan` with an anchor plan, a step builder, and explicit
   row and iteration limits. The step receives the previous iteration's
   accepted rows. An empty frontier ends the evaluation. Reaching a limit
   before that point returns an error.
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
   The default waits for the recursive plan to succeed before opening the
   main plan. With `AllowIndependentWork`, independent exchanges can start
   early and relation consumers block only when they need a row that has yet
   to arrive. Enable overlap only when the host has established that the
   effects can safely interleave.

Each open has its own working frontier, duplicate set, and relation rows.
Columns must contain immutable values. Recursive rows are retained for
multiple scans within the main query. The row limit bounds the number of
candidates examined, including duplicates. It does not bound row width.
Parallel partitions have no defined output order. A failed recursion can
leave partial output in overlap mode. Close cancels remaining work and
waits for recursive cursors to finish. Child plans retain their usual access,
journal, and effect rules.

StackQL SQL syntax and its session settings belong to the host integration.
