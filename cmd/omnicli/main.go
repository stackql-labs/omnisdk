// Command omnicli exercises System-G query graphs against cloud APIs (real or a mock endpoint),
// emitting JSONL. It is a THIN consumer of the public facade (pkg/omnisdk) and imports nothing from
// internal/ — every command plans a method (or a merge of methods) via omnisdk and streams the rows.
// This is the shape a consumer such as stackql sees: discover resources/methods, then run one.
//
//	./build/omnicli list --aws-region us-east-1          # aws.s3.buckets.enumerate → JSONL
//	./build/omnicli encryption --aws-region us-east-1    # aws.s3.buckets.encryption (β bowtie) → JSONL
//	./build/omnicli blob-audit-shallow --aws-region us-east-1 --project P   # AWS+Azure+GCP merged
package main

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/stackql-labs/omnisdk/pkg/docparse/dsl"
	"github.com/stackql-labs/omnisdk/pkg/encode"
	"github.com/stackql-labs/omnisdk/pkg/omnisdk"
	"github.com/stackql-labs/omnisdk/pkg/query"
	"github.com/stackql-labs/omnisdk/public/authorization"
)

func main() {
	var outPath, logPath, endpoint string
	var accessPath, callerTokenEnv string
	var insecureTLS, showCredentials bool
	var awsRegion string
	var t tune

	root := &cobra.Command{
		Use:           "omnicli",
		Short:         "Run System-G query graphs via the omnisdk facade (JSONL output)",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	factory := omnisdk.NewClientContextFactory(omnisdk.ClientOptions{TrustedLocal: true})
	var call omnisdk.ClientContext
	defer func() {
		if call != nil {
			_ = call.Close()
		}
	}()
	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		ctx, err := accessContext(cmd.Context(), accessPath, callerTokenEnv)
		if err != nil {
			return err
		}
		if accessPath != "" {
			if showCredentials {
				if err := authorization.Check(ctx, "credentials", "reveal"); err != nil {
					return err
				}
			}
			if err := authorization.Check(ctx, "command/omnicli/"+cmd.Name(), "execute"); err != nil {
				return err
			}
		}
		binding, err := omnisdk.LocalBinding()
		if err != nil {
			return err
		}
		if caller, ok := ctx.Value(sessionKey{}).(authorization.Session); ok {
			binding.Caller = caller
			binding.Subject = caller.Principal().ID()
			binding.Issuer = "omnicli"
			binding.Method = "directory"
			binding.Tenant = binding.Subject
		}
		call, err = factory.NewCall(ctx, binding)
		if err != nil {
			return err
		}
		root.SetContext(call)
		cmd.SetContext(call)
		return nil
	}
	pf := root.PersistentFlags()
	pf.StringVar(&accessPath, "access-config", "", "caller authentication, directory and policy JSON file")
	pf.StringVar(&callerTokenEnv, "caller-token-env", "", "environment variable containing the caller bearer or JWT credential")
	pf.StringVarP(&outPath, "out", "o", "", "output file (default stdout)")
	pf.StringVar(&logPath, "log", "", "log raw responses to this file (default off)")
	pf.StringVar(&endpoint, "endpoint", "", "endpoint override, path-style (e.g. http://localhost:8085); default real cloud")
	pf.BoolVar(&showCredentials, "show-credentials", false, "keep auth values (assertion, bearer token) in doc-graph results; dropped by default")
	pf.BoolVar(&insecureTLS, "tls-skip-verify", false, "accept a self-signed certificate; only applies with --endpoint")
	pf.IntVar(&t.parallelism, "parallelism", 16, "max concurrent fan-out units: bind-join inners, and IaC keys converging at once")
	pf.IntVar(&t.perHost, "max-per-host", 8, "max concurrent requests per backend host")
	pf.IntVar(&t.retryTries, "retry-tries", 4, "total attempts per request incl. the first (ephemeral failures)")
	pf.Float64Var(&t.retryRate, "retry-rate", 20, "max aggregate retries per second across the run")
	pf.IntVar(&t.limit, "limit", 0, "stop cleanly after N output records (0 = unlimited)")
	pf.IntVar(&t.rowsAhead, "rows-ahead", 0, "rows a stage may produce before its reader takes them (0 = default 1024, negative = unbounded)")
	pf.IntVar(&t.pagesAhead, "pages-ahead", 0, "responses a request may fetch ahead of its reader (0 = default 2, negative = unbounded)")
	pf.StringVar(&awsRegion, "aws-region", "", "AWS region (required for AWS commands; scope, not read from env)")

	// streamRows opens a planned query and encodes each row as JSONL. Shared by the single-method and
	// merged paths — the facade owns the run policies, ret/abort/limit, and the concurrency-safe log.
	streamRows := func(pl omnisdk.Plan, w io.Writer) error {
		rows, err := pl.Open(call)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			if err := writeLine(w, rows.Row()); err != nil {
				return err
			}
		}
		return rows.Err()
	}
	streamIACRows := func(pl omnisdk.Plan, w io.Writer) error {
		rows, err := pl.Open(call)
		if err != nil {
			return err
		}
		defer rows.Close()
		failed := false
		for rows.Next() {
			row := rows.Row()
			if err := writeLine(w, row); err != nil {
				return err
			}
			status, _ := row["status"].(string)
			if strings.HasPrefix(status, "failed") || status == "outstanding" {
				failed = true
			}
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if failed {
			return fmt.Errorf("IaC run incomplete; retain the ledger and inspect result rows")
		}
		return nil
	}
	// withSinks opens the out + log writers, runs fn, and closes them (surfacing close errors only if
	// fn itself succeeded). Both are plain writers — the facade wraps the log in its own async sink.
	withSinks := func(fn func(cmd *cobra.Command, w, logw io.Writer) error) func(*cobra.Command, []string) error {
		return func(cmd *cobra.Command, _ []string) (err error) {
			w, closeOut, e := openOut(outPath)
			if e != nil {
				return e
			}
			defer func() {
				if ce := closeOut(); ce != nil && err == nil {
					err = ce
				}
			}()
			logw, closeLog, e := openLog(logPath)
			if e != nil {
				return e
			}
			defer func() {
				if ce := closeLog(); ce != nil && err == nil {
					err = ce
				}
			}()
			return fn(cmd, w, logw)
		}
	}
	root.AddCommand(&cobra.Command{
		Use: "whoami", Short: "Show the authenticated caller's directory principal", Args: cobra.NoArgs,
		RunE: withSinks(func(cmd *cobra.Command, w, _ io.Writer) error {
			caller, err := currentCaller(cmd.Context())
			if err != nil {
				return err
			}
			return writeLine(w, map[string]any{"principal": caller.ID()})
		}),
	}, &cobra.Command{
		Use: "groups", Short: "Show the authenticated caller's directory groups", Args: cobra.NoArgs,
		RunE: withSinks(func(cmd *cobra.Command, w, _ io.Writer) error {
			caller, err := currentCaller(cmd.Context())
			if err != nil {
				return err
			}
			groups := caller.Groups()
			if groups == nil {
				groups = []string{}
			}
			return writeLine(w, map[string]any{"groups": groups})
		}),
	})
	root.AddCommand(&cobra.Command{
		Use:   "doc-update-routes <registry> <resource-address> <changed-attributes-json>",
		Short: "List declared update recommendations without executing them", Args: cobra.ExactArgs(3),
		RunE: withSinks(func(cmd *cobra.Command, w, _ io.Writer) error {
			pos := cmd.Flags().Args()
			var changed []string
			if err := json.Unmarshal([]byte(pos[2]), &changed); err != nil {
				return fmt.Errorf("changed attributes must be a JSON string array: %w", err)
			}
			if strings.TrimSpace(pos[2]) == "null" {
				return fmt.Errorf("changed attributes must be a JSON string array")
			}
			candidates, err := omnisdk.UpdateCandidates(call, pos[0], map[string][]string{pos[1]: changed}, omnisdk.Args{})
			if err != nil {
				return err
			}
			for _, c := range candidates {
				if err := writeLine(w, map[string]any{"resource": c.Resource(), "target": c.Target(), "target_resource": c.TargetResource(), "target_method": c.TargetMethod(), "priority": c.Priority(), "source": c.Source(), "location": c.Location()}); err != nil {
					return err
				}
			}
			return nil
		}),
	})
	// withArgs is the shared shape: mkArgs assembles the method's scope/auth Args from flags; the run
	// knobs, endpoint, and log are filled in here so every command applies them identically.
	withArgs := func(mkArgs func(*cobra.Command) (omnisdk.Args, error), plan func(omnisdk.Args) (omnisdk.Plan, error)) func(*cobra.Command, []string) error {
		return withSinks(func(cmd *cobra.Command, w, logw io.Writer) error {
			a, e := mkArgs(cmd)
			if e != nil {
				return e
			}
			a.Endpoint, a.Log, a.Tuning = endpoint, logw, t.facade()
			a.InsecureSkipTLSVerify = insecureTLS
			pl, e := plan(a)
			if e != nil {
				return e
			}
			return streamRows(pl, w)
		})
	}
	// runFacade plans ONE method; runMerged fans several into one cursor (the multi-cloud audit).
	runFacade := func(path string, mkArgs func(*cobra.Command) (omnisdk.Args, error)) func(*cobra.Command, []string) error {
		return withArgs(mkArgs, func(a omnisdk.Args) (omnisdk.Plan, error) { return omnisdk.New(call, path, a) })
	}
	runMerged := func(paths []string, mkArgs func(*cobra.Command) (omnisdk.Args, error)) func(*cobra.Command, []string) error {
		return withArgs(mkArgs, func(a omnisdk.Args) (omnisdk.Plan, error) { return omnisdk.NewMerged(call, paths, a) })
	}
	regionArgs := func(_ *cobra.Command) (omnisdk.Args, error) {
		return omnisdk.Args{Params: map[string]string{"region": awsRegion}}, nil
	}

	// ---- AWS ------------------------------------------------------------------
	root.AddCommand(&cobra.Command{
		Use:   "list",
		Short: "Enumerate S3 buckets → JSONL {name, created, arn} (aws.s3.buckets.enumerate)",
		RunE:  runFacade("aws.s3.buckets.enumerate", regionArgs),
	})
	root.AddCommand(&cobra.Command{
		Use:   "encryption",
		Short: "ListBuckets ⋈ GetBucketEncryption (β bowtie) → JSONL (aws.s3.buckets.encryption)",
		RunE:  runFacade("aws.s3.buckets.encryption", regionArgs),
	})
	provCmd := &cobra.Command{
		Use:   "provision",
		Short: "Create a VPC then a subnet in it (β flow); CREATES REAL AWS RESOURCES",
		RunE: runFacade("aws.ec2.networks.provision", func(cmd *cobra.Command) (omnisdk.Args, error) {
			return omnisdk.Args{Params: map[string]string{
				"region":      awsRegion,
				"vpc_cidr":    mustFlag(cmd, "vpc-cidr"),
				"subnet_cidr": mustFlag(cmd, "subnet-cidr"),
			}}, nil
		}),
	}
	provCmd.Flags().String("vpc-cidr", "", "VPC CIDR block, e.g. 10.0.0.0/16 (required)")
	provCmd.Flags().String("subnet-cidr", "", "subnet CIDR block, e.g. 10.0.1.0/24 (required)")
	root.AddCommand(provCmd)

	// IaC: a client names a blueprint handle and supplies its inputs. Idempotence, ordering, locking
	// and compensation are the system's problem, not the caller's.
	root.AddCommand(&cobra.Command{
		Use:   "iac-handles",
		Short: "List the precanned deployments addressable by handle",
		RunE: func(*cobra.Command, []string) error {
			type published struct {
				Handle  string          `json:"handle"`
				Summary string          `json:"summary"`
				Params  []omnisdk.Param `json:"params"`
			}
			var out []published
			for _, b := range omnisdk.Blueprints() {
				out = append(out, published{Handle: b.Handle(), Summary: b.Summary(), Params: b.Params()})
			}
			return printJSON(out)
		},
	})

	// Declared IaC: a resource states its provider, its document address and the residue its document
	// leaves unsaid. No Go entry is added for a new service — the same relationship doc-graph has to
	// a query.
	root.AddCommand(docMergeCommand())
	for _, preview := range []bool{false, true} {
		command := &cobra.Command{
			Use:   "iac-apply <registry> <spec-json | @file>",
			Short: "Converge resources declared inline or in a file against provider documents; CREATES REAL RESOURCES",
			Long: `Converge resources declared inline or in a file against provider documents.

The spec is JSON, or @path to read it from a file. --name and --state name the collection and where
its ledger lives, over whatever the spec says; a file holding only resources needs both.`,
			Args: cobra.ExactArgs(2),
			RunE: withSinks(func(cmd *cobra.Command, w, logw io.Writer) error {
				raw := []byte(cmdArgs(cmd)[1])
				if path, isFile := strings.CutPrefix(cmdArgs(cmd)[1], "@"); isFile {
					b, err := os.ReadFile(path)
					if err != nil {
						return fmt.Errorf("spec file: %w", err)
					}
					raw = b
				}
				var changeSet omnisdk.ChangeSet
				applySaved, _ := cmd.Flags().GetBool("change-set")
				if applySaved {
					if err := json.Unmarshal(raw, &changeSet); err != nil {
						return fmt.Errorf("change set: %w", err)
					}
					raw = changeSet.Desired
				}
				var spec struct {
					Name   string         `json:"name"`
					State  string         `json:"state"`
					RunID  string         `json:"run_id,omitempty"`
					Inputs map[string]any `json:"inputs,omitempty"`
					Args   *omnisdk.Args  `json:"args,omitempty"`
				}
				if applySaved {
					spec.Name, spec.State = changeSet.Target.Collection, changeSet.Target.State
				}
				// A file of resources alone is a list; it carries no collection, state or args.
				if trimmed := bytes.TrimSpace(raw); len(trimmed) > 0 && trimmed[0] == '{' {
					decoder := json.NewDecoder(bytes.NewReader(raw))
					decoder.UseNumber()
					if err := decoder.Decode(&spec); err != nil {
						return fmt.Errorf("spec json: %w", err)
					}
				}
				resources, err := omnisdk.ParseResources(raw)
				if err != nil {
					return fmt.Errorf("spec: %w", err)
				}
				for flag, field := range map[string]*string{"name": &spec.Name, "state": &spec.State, "run-id": &spec.RunID} {
					if v, _ := cmd.Flags().GetString(flag); v != "" {
						*field = v
					}
				}
				a := omnisdk.Args{}
				if spec.Args != nil {
					a = *spec.Args
				}
				argsJSON, _ := cmd.Flags().GetString("args")
				if argsJSON != "" {
					argsRaw := []byte(argsJSON)
					if path, file := strings.CutPrefix(argsJSON, "@"); file {
						argsRaw, err = os.ReadFile(path)
						if err != nil {
							return err
						}
					}
					decoder := json.NewDecoder(bytes.NewReader(argsRaw))
					decoder.UseNumber()
					if err := decoder.Decode(&a); err != nil {
						return fmt.Errorf("args: %w", err)
					}
				}
				bindingInput, _ := cmd.Flags().GetString("input")
				if err := configureResourceBindings(resources, &a, spec.Inputs, bindingInput); err != nil {
					return err
				}
				if a.Params == nil {
					a.Params = map[string]string{}
				}
				if _, given := a.Params["region"]; !given && awsRegion != "" {
					a.Params["region"] = awsRegion
				}
				a.Log = logw
				if a.Endpoint == "" {
					a.Endpoint = endpoint
				}
				if !a.InsecureSkipTLSVerify {
					a.InsecureSkipTLSVerify = insecureTLS
				}
				// The spec's own tuning wins; the flags apply where it says nothing, as for run.
				if (a.Tuning == omnisdk.Tuning{}) {
					a.Tuning = t.facade()
				}
				registry := cmdArgs(cmd)[0]
				desired := omnisdk.DesiredState(resources)
				wal := omnisdk.NewLedger(spec.Name, spec.State, runIDOr(spec.RunID))
				if preview {
					set, err := omnisdk.Preview(call, registry, desired, wal, a)
					if err != nil {
						return err
					}
					return json.NewEncoder(w).Encode(set)
				}
				var pl omnisdk.Plan
				if applySaved {
					pl, err = omnisdk.ApplyChangeSet(call, registry, changeSet, wal, a)
				} else {
					pl, err = omnisdk.Prepare(call, registry, desired, wal, a)
				}
				if err != nil {
					return err
				}
				return streamIACRows(pl, w)
			}),
		}
		command.Flags().String("input", "", "explicit binding inputs as a JSON object or @file; overrides matching file inputs")
		command.Flags().String("name", "", "collection to apply under, over the spec's name")
		command.Flags().String("state", "", "directory holding the collection's ledger, over the spec's state")
		command.Flags().String("run-id", "", "journal name for this run, over the spec's (default: a UTC timestamp)")
		command.Flags().String("args", "", "execution options as a JSON object or @file")
		if preview {
			command.Use = "iac-plan <registry> <spec-json | @file>"
			command.Short = "Preview desired-state changes and emit a JSON change set"
			command.Long = ""
		} else {
			command.Flags().Bool("change-set", false, "apply a saved change set from iac-plan")
		}
		root.AddCommand(command)
	}

	iacCmd := &cobra.Command{
		Use:   "iac",
		Short: "Converge a deployment by handle, with a durable ledger; CREATES REAL RESOURCES",
		RunE: withSinks(func(cmd *cobra.Command, w, logw io.Writer) error {
			handle := mustFlag(cmd, "handle")
			bp, ok := omnisdk.BlueprintFor(handle)
			if !ok {
				return fmt.Errorf("unknown handle %q; see `omnicli iac-handles`", handle)
			}
			inputs, err := jsonInputs(mustFlag(cmd, "input"))
			if err != nil {
				return fmt.Errorf("--input: %w", err)
			}
			// Region is a global flag rather than an input, so it reads the same way as every other
			// AWS command; an explicit input still wins.
			if _, given := inputs["region"]; !given && awsRegion != "" {
				inputs["region"] = awsRegion
			}
			resources, err := bp.Resources(inputs)
			if err != nil {
				return err
			}
			a := omnisdk.Args{Params: map[string]string{"region": inputs["region"]}}
			a.Endpoint, a.Log, a.Tuning = endpoint, logw, t.facade()
			a.InsecureSkipTLSVerify = insecureTLS
			pl, err := omnisdk.Prepare(call, mustFlag(cmd, "registry"), omnisdk.DesiredState(resources),
				omnisdk.NewLedger(mustFlag(cmd, "name"), mustFlag(cmd, "state"), runIDOr(mustFlag(cmd, "run-id"))), a)
			if err != nil {
				return err
			}
			return streamIACRows(pl, w)
		}),
	}
	iacCmd.Flags().String("registry", "", "provider-document registry root; every effect is compiled from the document that declares it (required)")
	iacCmd.Flags().String("handle", "", "blueprint to converge, e.g. aws-vpc-subnet (required)")
	iacCmd.Flags().String("name", "", "collection name; the ledger key prefix and the correlation tag (required)")
	iacCmd.Flags().String("state", "", "directory holding the ledger and run journals; local disk only (required)")
	iacCmd.Flags().String("input", "", `blueprint inputs as a JSON object, e.g. {"vpc_cidr":"10.0.0.0/16"} (required)`)
	iacCmd.Flags().String("run-id", "", "journal name for this run (default: a UTC timestamp)")
	// Scope is explicit input, never inferred: which deployment, under which name, recorded in which
	// ledger are the three things a wrong guess would silently apply to the wrong resources.
	for _, f := range []string{"registry", "handle", "name", "state", "input"} {
		_ = iacCmd.MarkFlagRequired(f)
	}
	root.AddCommand(iacCmd)

	iacDestroy := &cobra.Command{
		Use:   "iac-destroy",
		Short: "Destroy everything a collection's ledger holds, dependents first; DELETES REAL RESOURCES",
		RunE: withSinks(func(cmd *cobra.Command, w, logw io.Writer) error {
			a := omnisdk.Args{Params: map[string]string{}}
			if p := mustFlag(cmd, "params"); p != "" {
				if err := json.Unmarshal([]byte(p), &a.Params); err != nil {
					return fmt.Errorf("--params: %w", err)
				}
			}
			if _, given := a.Params["region"]; !given && awsRegion != "" {
				a.Params["region"] = awsRegion
			}
			a.Endpoint, a.Log, a.Tuning = endpoint, logw, t.facade()
			a.InsecureSkipTLSVerify = insecureTLS
			keys, err := cmd.Flags().GetStringArray("key")
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("key") && len(keys) == 0 {
				return fmt.Errorf("--key requires a nonempty resource key")
			}
			pl, err := omnisdk.Prepare(call, mustFlag(cmd, "registry"), omnisdk.Destroy(keys...),
				omnisdk.NewLedger(mustFlag(cmd, "name"), mustFlag(cmd, "state"), runIDOr(mustFlag(cmd, "run-id"))), a)
			if err != nil {
				return err
			}
			return streamIACRows(pl, w)
		}),
	}
	iacDestroy.Flags().StringArray("key", nil, "delete only this resource key; repeat for multiple keys; retained dependents block deletion")
	iacDestroy.Flags().String("registry", "", "provider-document registry root (required)")
	iacDestroy.Flags().String("name", "", "collection to destroy (required)")
	iacDestroy.Flags().String("state", "", "directory holding the collection's ledger (required)")
	iacDestroy.Flags().String("params", "", `scope the deletes run in, as a JSON object, e.g. {"subscription_id":"…"}`)
	iacDestroy.Flags().String("run-id", "", "journal name for this run (default: a UTC timestamp)")
	for _, f := range []string{"registry", "name", "state"} {
		_ = iacDestroy.MarkFlagRequired(f)
	}
	root.AddCommand(iacDestroy)
	root.AddCommand(iacRecoverCommand(withSinks(func(cmd *cobra.Command, w, logw io.Writer) error {
		plan, err := omnisdk.Prepare(call, "", omnisdk.Recover(mustFlag(cmd, "key"), mustFlag(cmd, "outcome"), mustFlag(cmd, "identity"), mustFlag(cmd, "version")), omnisdk.NewLedger(mustFlag(cmd, "name"), mustFlag(cmd, "state"), runIDOr(mustFlag(cmd, "run-id"))), omnisdk.Args{})
		if err != nil {
			return err
		}
		return streamIACRows(plan, w)
	})))

	// ---- GCP ------------------------------------------------------------------
	gcpCmd := &cobra.Command{
		Use:   "gcp-provision",
		Short: "GCP: OAuth → CreateNetwork → poll → CreateSubnet → poll (β token + async); CREATES REAL GCP RESOURCES",
		RunE: runFacade("gcp.compute.networks.provision", func(cmd *cobra.Command) (omnisdk.Args, error) {
			return omnisdk.Args{Params: map[string]string{
				"project": mustFlag(cmd, "project"),
				"region":  mustFlag(cmd, "region"),
			}}, nil
		}),
	}
	gcpCmd.Flags().String("project", "", "GCP project to provision into (required)")
	gcpCmd.Flags().String("region", "us-central1", "GCP region for the subnetwork")
	root.AddCommand(gcpCmd)

	// ---- Azure ----------------------------------------------------------------
	root.AddCommand(&cobra.Command{
		Use:   "azure-vnets",
		Short: "Azure: every subnet under every VNet under every subscription (env creds: AZURE_*)",
		RunE:  runFacade("azure.network.subnets.list", func(_ *cobra.Command) (omnisdk.Args, error) { return omnisdk.Args{}, nil }),
	})

	// ---- blob-audit-shallow: per-object blob-store encryption status ----------
	awsBlob := &cobra.Command{
		Use:   "blob-audit-shallow-aws",
		Short: "AWS S3 bucket audit (aws.s3.buckets.list)",
		RunE:  runFacade("aws.s3.buckets.list", regionArgs),
	}
	root.AddCommand(awsBlob)
	root.AddCommand(&cobra.Command{
		Use:   "blob-audit-shallow-azure",
		Short: "Azure blob-container audit (azure.storage.containers.list, env creds)",
		RunE:  runFacade("azure.storage.containers.list", func(_ *cobra.Command) (omnisdk.Args, error) { return omnisdk.Args{}, nil }),
	})
	azAuth := &cobra.Command{
		Use:   "blob-audit-shallow-azure-auth",
		Short: "Azure blob-container audit with config-driven auth (--auth JSON: client_credentials | bearer)",
		RunE: runFacade("azure.storage.containers.list", func(cmd *cobra.Command) (omnisdk.Args, error) {
			a, err := loadFacadeAuth(mustFlag(cmd, "auth"))
			return omnisdk.Args{AuthByProvider: map[string]*omnisdk.Auth{"azure": &a}}, err
		}),
	}
	azAuth.Flags().String("auth", "", "auth config as JSON, or @file (required)")
	_ = azAuth.MarkFlagRequired("auth")
	root.AddCommand(azAuth)
	gcpBlob := &cobra.Command{
		Use:   "blob-audit-shallow-gcp",
		Short: "GCP Cloud Storage bucket audit in a project (google.storage.buckets.list)",
		RunE: runFacade("google.storage.buckets.list", func(cmd *cobra.Command) (omnisdk.Args, error) {
			return omnisdk.Args{Params: map[string]string{"google_project": mustFlag(cmd, "project")}}, nil
		}),
	}
	requireProject(gcpBlob)
	root.AddCommand(gcpBlob)
	gcpBlobOrg := &cobra.Command{
		Use:   "blob-audit-shallow-gcp-org",
		Short: "GCP bucket audit across an ENTIRE org (google.storage.buckets.list, org scope)",
		RunE: runFacade("google.storage.buckets.list", func(cmd *cobra.Command) (omnisdk.Args, error) {
			return omnisdk.Args{Params: map[string]string{"google_org": mustFlag(cmd, "gcp-org")}}, nil
		}),
	}
	requireGcpOrg(gcpBlobOrg)
	root.AddCommand(gcpBlobOrg)

	// Combined = NewMerged: three disjoint DAGs fanned into ONE output cursor (System-G owns even
	// disconnected graphs under a single output node; the consumer opens one Plan).
	blobMethods := []string{"aws.s3.buckets.list", "azure.storage.containers.list", "google.storage.buckets.list"}
	allBlob := &cobra.Command{
		Use:   "blob-audit-shallow",
		Short: "Blob-store encryption status across AWS+Azure+GCP, merged into one cursor",
		RunE: runMerged(blobMethods, func(cmd *cobra.Command) (omnisdk.Args, error) {
			return omnisdk.Args{Params: map[string]string{"region": awsRegion, "google_project": mustFlag(cmd, "project")}}, nil
		}),
	}
	requireProject(allBlob)
	root.AddCommand(allBlob)
	allBlobOrg := &cobra.Command{
		Use:   "blob-audit-shallow-org",
		Short: "Org-wide blob audit across AWS+Azure+GCP (Azure=all subs, GCP=whole org via --gcp-org)",
		RunE: runMerged(blobMethods, func(cmd *cobra.Command) (omnisdk.Args, error) {
			return omnisdk.Args{Params: map[string]string{"region": awsRegion, "google_org": mustFlag(cmd, "gcp-org")}}, nil
		}),
	}
	requireGcpOrg(allBlobOrg)
	root.AddCommand(allBlobOrg)

	// ---- document-driven: no catalog entry, the provider doc IS the metadata ---
	docCmd := &cobra.Command{
		Use:   "doc-select <provider> <doc.yaml> <resource>",
		Short: "Run a resource's SELECT straight from a stackql provider document (e.g. doc-select aws ec2.yaml instances)",
		Args:  cobra.ExactArgs(3),
		RunE: withSinks(func(cmd *cobra.Command, w, logw io.Writer) error {
			pos := cmd.Flags().Args()
			doc, err := os.ReadFile(pos[1])
			if err != nil {
				return err
			}
			a := omnisdk.Args{
				Params:   map[string]string{"region": awsRegion},
				Endpoint: endpoint,
				Log:      logw,
				Tuning:   t.facade(),
			}
			pl, err := omnisdk.NewFromDoc(call, doc, pos[0], pos[2], a)
			if err != nil {
				return err
			}
			return streamRows(pl, w)
		}),
	}
	root.AddCommand(docCmd)

	// doc-catalog: what a provider BUNDLE makes addressable.
	// doc-catalog drills DOWN by how many arguments you give it: bundle → services, +service →
	// resources, +resource → methods. Documents are parsed on demand and not retained by a listing,
	// so walking a 232-service bundle costs one document at a time.
	catCmd := &cobra.Command{
		Use:   "doc-catalog <dir> [provider] [service] [resource]",
		Short: "Browse a provider bundle OR a registry root: providers → services → resources → methods",
		Args:  cobra.RangeArgs(1, 4),
		RunE: func(cmd *cobra.Command, args []string) error {
			quiet, _ := cmd.Flags().GetBool("quiet")
			switch len(args) {
			case 4:
				ms, err := omnisdk.DocMethods(call, args[0], args[1], args[2], args[3])
				if err != nil {
					return err
				}
				if quiet {
					for _, m := range ms {
						fmt.Println(m.Name)
					}
					return nil
				}
				return printJSON(ms)
			case 3:
				rs, err := omnisdk.DocResources(call, args[0], args[1], args[2])
				if err != nil {
					return err
				}
				if quiet {
					for _, r := range rs {
						fmt.Println(r)
					}
					return nil
				}
				return printJSON(rs)
			case 2:
				services, addresses, err := omnisdk.DocCatalog(call, args[0], args[1])
				if err != nil {
					return err
				}
				if quiet {
					for _, a := range addresses {
						fmt.Println(a)
					}
					return nil
				}
				return printJSON(map[string]any{
					"services": services, "service_count": len(services),
					"addresses": addresses, "address_count": len(addresses),
				})
			default:
				// A registry root has no single catalogue to list, so listing it lists the providers.
				if provs, err := omnisdk.DocProviders(call, args[0]); err == nil {
					if quiet {
						for p := range provs {
							fmt.Println(p)
						}
						return nil
					}
					return printJSON(provs)
				}
				services, addresses, err := omnisdk.DocCatalog(call, args[0])
				if err != nil {
					return err
				}
				if quiet {
					for _, a := range addresses {
						fmt.Println(a)
					}
					return nil
				}
				return printJSON(map[string]any{
					"services": services, "service_count": len(services),
					"addresses": addresses, "address_count": len(addresses),
				})
			}
		},
	}
	catCmd.Flags().BoolP("quiet", "q", false, "print bare addresses, one per line")
	root.AddCommand(catCmd)

	// doc-run: run one address out of a bundle.
	// A document describes one provider and cannot state a relationship spanning two, or one its
	// author simply left out. doc-graph lets the query say what the documents do not.
	// graphPlan plans one doc-graph spec against registry: the shared parsing behind doc-graph and
	// doc-union.
	graphPlan := func(registry, raw string, logw io.Writer) (omnisdk.Plan, error) {
		var spec struct {
			Nodes []struct {
				Alias   string            `json:"alias"`
				Address string            `json:"address"`
				Params  map[string]string `json:"params,omitempty"`
				Verb    string            `json:"verb,omitempty"`
				Body    map[string]any    `json:"body,omitempty"`
				// On is what a match is: this node's column compared with a literal or another node's,
				// matched on this node's rows, never sent. Outer keeps each upstream row it matches
				// nothing for — a LEFT JOIN; without it, unmatched rows are dropped — an inner join.
				Outer bool `json:"outer,omitempty"`
				On    []struct {
					Left     string `json:"left"`                // "<alias>.<column>"
					Op       string `json:"op"`                  // = <> < <= > >=
					Right    any    `json:"right,omitempty"`     // a literal
					RightCol string `json:"right_col,omitempty"` // or "<alias>.<column>"
				} `json:"on,omitempty"`
				// Terminate bounds the cycle through this node; any bound reached stops it.
				Terminate *struct {
					Rounds  int    `json:"rounds,omitempty"`
					Records int    `json:"records,omitempty"`
					Within  string `json:"within,omitempty"`
				} `json:"terminate,omitempty"`
			} `json:"nodes"`
			Wirings []struct {
				To      string `json:"to"`
				Inbound []struct {
					From string `json:"from"`
					Src  string `json:"src"`
					As   string `json:"as,omitempty"`
				} `json:"inbound"`
				Candidates []omnisdk.InboundCandidate `json:"candidates,omitempty"`
				Transform  *dsl.Transform             `json:"transform,omitempty"`
				ViaType    string                     `json:"via_type,omitempty"`
				Via        string                     `json:"via,omitempty"`
				Provides   []string                   `json:"provides,omitempty"`
			} `json:"wirings"`
			Overrides []struct {
				Address     string `json:"address"`
				ObjectKey   string `json:"object_key,omitempty"`
				MediaType   string `json:"media_type,omitempty"`
				ProgramType string `json:"program_type,omitempty"`
				Program     string `json:"program,omitempty"`
				Poll        *struct {
					StatusPath  string `json:"status_path"`
					Done        string `json:"done"`
					Interval    string `json:"interval"`
					MaxAttempts int    `json:"max_attempts"`
				} `json:"poll,omitempty"`
			} `json:"overrides,omitempty"`
			Patches  []omnisdk.DocPatch `json:"patches,omitempty"`
			Branches []struct {
				Alias string `json:"alias"`
				Arms  []struct {
					Label string `json:"label"`
					// When compares a node's column with a value; absent takes every row left.
					When *struct {
						Left  string `json:"left"` // "<alias>.<column>"
						Op    string `json:"op"`   // = <> < <= > >=
						Right any    `json:"right"`
					} `json:"when,omitempty"`
				} `json:"arms"`
				Gates []struct {
					Arm string `json:"arm"`
					To  string `json:"to"`
				} `json:"gates"`
			} `json:"branches,omitempty"`
			DocCache    *omnisdk.DocCache `json:"doc_cache,omitempty"`
			Projections []struct {
				Alias  string       `json:"alias"`
				Select []selectJSON `json:"select"`
			} `json:"projections,omitempty"`
			Args *omnisdk.Args `json:"args,omitempty"`
		}
		if err := json.Unmarshal([]byte(raw), &spec); err != nil {
			return nil, fmt.Errorf("graph json: %w", err)
		}
		nodes := make([]omnisdk.Node, 0, len(spec.Nodes))
		for _, n := range spec.Nodes {
			verb := n.Verb
			if verb == "" {
				verb = "select"
			}
			node := omnisdk.NewMutationNode(n.Alias, n.Address, verb, n.Params, nil, n.Body)
			if n.Outer || len(n.On) > 0 {
				var on []query.Predicate
				for _, c := range n.On {
					left, err := columnRef(c.Left)
					if err != nil {
						return nil, fmt.Errorf("node %s, on: %w", n.Alias, err)
					}
					var right query.Expr = query.NewLiteral(c.Right)
					if c.RightCol != "" {
						if right, err = columnRef(c.RightCol); err != nil {
							return nil, fmt.Errorf("node %s, on: %w", n.Alias, err)
						}
					}
					on = append(on, query.NewCompare(query.CompareOp(c.Op), left, right))
				}
				if n.Outer {
					node = omnisdk.NewOuterNode(node, on)
				} else {
					node = omnisdk.NewMatchedNode(node, on) // listed once, matched on its rows
				}
			}
			nodes = append(nodes, node)
		}
		wirings := make([]omnisdk.Wiring, 0, len(spec.Wirings))
		for _, wr := range spec.Wirings {
			in := make([]omnisdk.Inbound, 0, len(wr.Inbound))
			for _, i := range wr.Inbound {
				in = append(in, omnisdk.NewInbound(i.From, i.Src, i.As))
			}
			if wr.Transform != nil {
				if wr.ViaType != "" || wr.Via != "" {
					return nil, fmt.Errorf("wiring %s: use transform or via, not both", wr.To)
				}
				wirings = append(wirings, omnisdk.NewWiringWithTransform(wr.To, in, *wr.Transform, wr.Provides...))
			} else {
				wirings = append(wirings, omnisdk.NewWiring(wr.To, in, wr.ViaType, wr.Via, wr.Provides...))
			}
			if len(wr.Candidates) > 0 {
				wirings[len(wirings)-1] = omnisdk.WithInboundCandidates(wirings[len(wirings)-1], wr.Candidates...)
			}
		}
		overrides := make([]omnisdk.Override, 0, len(spec.Overrides))
		for _, o := range spec.Overrides {
			if o.Poll == nil {
				overrides = append(overrides, omnisdk.NewOverride(o.Address, o.ObjectKey, o.MediaType, o.ProgramType, o.Program))
				continue
			}
			if o.ObjectKey != "" || o.MediaType != "" || o.ProgramType != "" {
				return nil, fmt.Errorf("override on %s: a poll is its own entry; state the correction in another", o.Address)
			}
			interval, err := time.ParseDuration(o.Poll.Interval)
			if err != nil {
				return nil, fmt.Errorf("override on %s: poll interval: %w", o.Address, err)
			}
			po, err := omnisdk.NewPollOverride(o.Address, omnisdk.Poll{StatusPath: o.Poll.StatusPath, Done: o.Poll.Done,
				Interval: interval, MaxAttempts: o.Poll.MaxAttempts})
			if err != nil {
				return nil, err
			}
			overrides = append(overrides, po)
		}
		projections := make([]omnisdk.Projection, 0, len(spec.Projections))
		for _, p := range spec.Projections {
			cols := make([]omnisdk.SelectColumn, 0, len(p.Select))
			for _, c := range p.Select {
				e, err := parseExpr(c.exprJSON)
				if err != nil {
					return nil, fmt.Errorf("projection on %s, column %q: %w", p.Alias, c.Out, err)
				}
				cols = append(cols, omnisdk.NewSelectColumn(c.Out, e))
			}
			pr, err := omnisdk.NewProjection(p.Alias, cols)
			if err != nil {
				return nil, err
			}
			projections = append(projections, pr)
		}
		g, err := omnisdk.NewGraphWithProjections(nodes, wirings, projections, overrides...)
		if err != nil {
			return nil, err
		}
		for _, b := range spec.Branches {
			var arms []omnisdk.Arm
			for _, a := range b.Arms {
				if a.When == nil {
					arms = append(arms, omnisdk.Otherwise(a.Label))
					continue
				}
				q, col, ok := strings.Cut(a.When.Left, ".")
				if !ok {
					return nil, fmt.Errorf("branch %s, arm %s: left %q must be <alias>.<column>", b.Alias, a.Label, a.When.Left)
				}
				arms = append(arms, omnisdk.NewArm(a.Label, query.NewCompare(query.CompareOp(a.When.Op),
					query.NewColumn(q, col), query.NewLiteral(a.When.Right))))
			}
			br, err := omnisdk.NewBranch(b.Alias, arms...)
			if err != nil {
				return nil, err
			}
			var gates []omnisdk.Gate
			for _, gt := range b.Gates {
				gates = append(gates, omnisdk.NewGate(b.Alias, gt.Arm, gt.To))
			}
			if g, err = omnisdk.WithBranch(g, br, gates...); err != nil {
				return nil, err
			}
		}
		for _, n := range spec.Nodes {
			if n.Terminate == nil {
				continue
			}
			var bounds []omnisdk.Termination
			if n.Terminate.Rounds != 0 {
				bounds = append(bounds, omnisdk.Rounds(n.Terminate.Rounds))
			}
			if n.Terminate.Records != 0 {
				bounds = append(bounds, omnisdk.Records(n.Terminate.Records))
			}
			if n.Terminate.Within != "" {
				d, err := time.ParseDuration(n.Terminate.Within)
				if err != nil {
					return nil, fmt.Errorf("terminate on %s: within: %w", n.Alias, err)
				}
				bounds = append(bounds, omnisdk.Within(d))
			}
			alias := n.Alias
			if alias == "" {
				alias = n.Address
			}
			if g, err = omnisdk.WithTermination(g, alias, omnisdk.AnyOf(bounds...)); err != nil {
				return nil, err
			}
		}
		a := omnisdk.Args{}
		if spec.Args != nil {
			a = *spec.Args
		}
		if a.Params == nil {
			a.Params = map[string]string{}
		}
		if _, given := a.Params["region"]; !given && awsRegion != "" {
			a.Params["region"] = awsRegion
		}
		a.Endpoint, a.Log, a.Tuning = endpoint, logw, t.facade()
		a.InsecureSkipTLSVerify = insecureTLS
		if showCredentials {
			a.Redaction = omnisdk.RedactNone()
		}
		if len(spec.Patches) > 0 {
			if spec.DocCache == nil {
				return nil, fmt.Errorf("patches need a doc_cache: where the patched documents are kept")
			}
			if registry, err = omnisdk.EffectiveRegistry(registry, spec.Patches, *spec.DocCache); err != nil {
				return nil, err
			}
		}
		return omnisdk.NewGraphQuery(call, registry, g, a)
	}
	docGraph := &cobra.Command{
		Use:   "doc-graph <dir> <graph-json>",
		Short: "Run several document exchanges joined by β edges the caller declares",
		Args:  cobra.ExactArgs(2),
		RunE: withSinks(func(cmd *cobra.Command, w, logw io.Writer) error {
			pl, err := graphPlan(cmdArgs(cmd)[0], cmdArgs(cmd)[1], logw)
			if err != nil {
				return err
			}
			return streamRows(pl, w)
		}),
	}
	root.AddCommand(docGraph)

	// doc-union: several doc-graph specs as one UNION ALL, each leg naming its columns alike.
	root.AddCommand(&cobra.Command{
		Use:   "doc-union <dir> <graph-json> <graph-json>...",
		Short: "UNION ALL of several doc-graph specs: every leg's rows in one stream",
		Args:  cobra.MinimumNArgs(3),
		RunE: withSinks(func(cmd *cobra.Command, w, logw io.Writer) error {
			args := cmdArgs(cmd)
			var legs []omnisdk.Plan
			for i, raw := range args[1:] {
				pl, err := graphPlan(args[0], raw, logw)
				if err != nil {
					return fmt.Errorf("leg %d: %w", i+1, err)
				}
				legs = append(legs, pl)
			}
			pl, err := omnisdk.UnionAll(legs...)
			if err != nil {
				return err
			}
			return streamRows(pl, w)
		}),
	})

	// doc-lint: report incongruities in a registry's documents, one finding per line.
	root.AddCommand(&cobra.Command{
		Use:   "doc-lint <dir> [provider...]",
		Short: "Report incongruities in provider documents (rows not located, unresolvable refs, indistinguishable methods)",
		Args:  cobra.MinimumNArgs(1),
		RunE: withSinks(func(cmd *cobra.Command, w, _ io.Writer) error {
			args := cmdArgs(cmd)
			findings, err := omnisdk.AnalyzeDocuments(args[0], args[1:]...)
			if err != nil {
				return err
			}
			for _, f := range findings {
				if err := writeLine(w, f); err != nil {
					return err
				}
			}
			return nil
		}),
	})

	root.AddCommand(&cobra.Command{
		Use:   "doc-run <dir> <address> [args-json]",
		Short: `Run an addressed exchange, e.g. doc-run ~/.stackql/src stackql_unstable_google.storage.buckets '{"params":{"project":"p"}}'`,
		Args:  cobra.RangeArgs(2, 3),
		RunE: withSinks(func(cmd *cobra.Command, w, logw io.Writer) error {
			pos := cmd.Flags().Args()
			var a omnisdk.Args
			if len(pos) == 3 {
				if err := json.Unmarshal([]byte(pos[2]), &a); err != nil {
					return fmt.Errorf("args: parse: %w", err)
				}
			}
			if a.Params == nil {
				a.Params = map[string]string{}
			}
			if _, ok := a.Params["region"]; !ok && awsRegion != "" {
				a.Params["region"] = awsRegion
			}
			a.Log = logw
			if a.Endpoint == "" {
				a.Endpoint = endpoint
			}
			if !a.InsecureSkipTLSVerify {
				a.InsecureSkipTLSVerify = insecureTLS
			}
			if (a.Tuning == omnisdk.Tuning{}) {
				a.Tuning = t.facade()
			}
			pl, err := omnisdk.NewSelectFromCatalog(call, pos[0], pos[1], a)
			if err != nil {
				return err
			}
			return streamRows(pl, w)
		}),
	})

	// ---- discovery (straight off the facade catalog) --------------------------
	resCmd := &cobra.Command{
		Use:   "resources [resource-path]",
		Short: "List resources (--filter regex) or show one resource's metadata (dot-path, e.g. google.storage.buckets)",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				r, ok := omnisdk.GetResource(call, args[0])
				if !ok {
					return fmt.Errorf("no resource %q", args[0])
				}
				return printJSON(r)
			}
			rs, err := omnisdk.Resources(call, mustFlag(cmd, "filter"))
			if err != nil {
				return err
			}
			if quiet, _ := cmd.Flags().GetBool("quiet"); quiet {
				for _, r := range rs {
					fmt.Println(r.Path)
				}
				return nil
			}
			return printJSON(rs)
		},
	}
	resCmd.Flags().String("filter", "", "regex to filter resource paths")
	resCmd.Flags().BoolP("quiet", "q", false, "print bare dot-paths, one per line (pipeable)")
	root.AddCommand(resCmd)
	methodsCmd := &cobra.Command{
		Use:   "methods <resource-path>",
		Short: "List a resource's methods and signatures (e.g. methods google.storage.buckets)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ms, err := omnisdk.Methods(call, args[0])
			if err != nil {
				return err
			}
			if quiet, _ := cmd.Flags().GetBool("quiet"); quiet {
				for _, m := range ms {
					fmt.Println(m.Path)
				}
				return nil
			}
			return printJSON(ms)
		},
	}
	methodsCmd.Flags().BoolP("quiet", "q", false, "print bare dot-paths, one per line (pipeable)")
	root.AddCommand(methodsCmd)
	root.AddCommand(&cobra.Command{
		Use:   "method <method-path>",
		Short: "Show one method's signature (input params + output schema)",
		Args:  cobra.ExactArgs(1),
		RunE: func(_ *cobra.Command, args []string) error {
			m, ok := omnisdk.GetMethod(call, args[0])
			if !ok {
				return fmt.Errorf("no method %q", args[0])
			}
			return printJSON(m)
		},
	})

	// run: the GENERIC form — plan and run ANY method, supplying its Args as a JSON object deserialized
	// with Go's intrinsic encoding/json (field names are case-insensitive; see the omnisdk.Args / Auth
	// DTOs — {"params":{...},"auth":{...},"endpoint":"...","tuning":{...}}). The transport log is wired
	// here; endpoint/tuning fall back to the global flags when the JSON omits them.
	root.AddCommand(&cobra.Command{
		Use:   "run <method-path> [args-json]",
		Short: `Run any method with Args as JSON, e.g. run google.storage.buckets.list '{"params":{"project":"p"}}'`,
		Args:  cobra.RangeArgs(1, 2),
		RunE: withSinks(func(cmd *cobra.Command, w, logw io.Writer) error {
			pos := cmd.Flags().Args()
			var a omnisdk.Args
			if len(pos) == 2 {
				if err := json.Unmarshal([]byte(pos[1]), &a); err != nil {
					return fmt.Errorf("args: parse: %w", err)
				}
			}
			a.Log = logw
			if a.Endpoint == "" {
				a.Endpoint = endpoint
			}
			if !a.InsecureSkipTLSVerify {
				a.InsecureSkipTLSVerify = insecureTLS
			}
			if (a.Tuning == omnisdk.Tuning{}) {
				a.Tuning = t.facade()
			}
			pl, err := omnisdk.New(call, pos[0], a)
			if err != nil {
				return err
			}
			return streamRows(pl, w)
		}),
	})

	if err := root.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, "omnicli:", err)
		os.Exit(1)
	}
}

// cmdArgs returns the positional arguments cobra parsed for a command whose RunE was wrapped by
// withSinks, which hides them behind its own signature.
func cmdArgs(cmd *cobra.Command) []string { return cmd.Flags().Args() }

// jsonInputs parses a blueprint's inputs: a JSON object of string keys to string values. Nested
// values (tags) are themselves JSON strings, which keeps one flag rather than one per parameter.
func jsonInputs(s string) (map[string]string, error) {
	if strings.TrimSpace(s) == "" {
		return map[string]string{}, nil
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(s), &raw); err != nil {
		return nil, fmt.Errorf("expected a JSON object: %w", err)
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		var str string
		if err := json.Unmarshal(v, &str); err == nil {
			out[k] = str
			continue
		}
		// A nested object (tags) is kept verbatim, so the blueprint parses it in its own terms.
		out[k] = string(v)
	}
	return out, nil
}

// requireProject / requireGcpOrg add the REQUIRED scope flag. Scope (which project / which org) is
// explicit user input — never inferred from env or the key — so runs are deterministic.
func requireProject(cmd *cobra.Command) {
	cmd.Flags().String("project", "", "GCP project to audit (required)")
	_ = cmd.MarkFlagRequired("project")
}

func requireGcpOrg(cmd *cobra.Command) {
	cmd.Flags().String("gcp-org", "", "GCP organization id to audit (required)")
	_ = cmd.MarkFlagRequired("gcp-org")
}

// openOut resolves the output writer (plain: streamRows encodes sequentially). Empty path → stdout.
func openOut(path string) (io.Writer, func() error, error) {
	if path == "" {
		return os.Stdout, func() error { return nil }, nil
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, nil, err
	}
	return f, f.Close, nil
}

// openLog resolves the raw-log writer; empty path means off (io.Discard). The facade wraps it in a
// concurrency-safe async sink internally (every exchange's log tap writes to it).
func openLog(path string) (io.Writer, func() error, error) {
	if path == "" {
		return io.Discard, func() error { return nil }, nil
	}
	f, err := os.Create(path)
	if err != nil {
		return nil, nil, err
	}
	return f, f.Close, nil
}

func mustFlag(cmd *cobra.Command, name string) string {
	v, _ := cmd.Flags().GetString(name)
	return v
}

// writeLine writes v as one JSON line, rendered as every omnisdk sink renders a value.
func writeLine(w io.Writer, v any) error {
	b, err := encode.JSON(v)
	if err != nil {
		return err
	}
	_, err = w.Write(append(b, '\n'))
	return err
}

// printJSON writes v as indented JSON to stdout (the discovery commands' output), rendered as every
// omnisdk sink renders a value and then indented.
func printJSON(v any) error {
	b, err := encode.JSON(v)
	if err != nil {
		return err
	}
	var out bytes.Buffer
	if err := json.Indent(&out, b, "", "  "); err != nil {
		return err
	}
	fmt.Println(out.String())
	return nil
}

// loadFacadeAuth reads a facade Auth DTO from inline JSON, or from a file when prefixed with '@'.
func loadFacadeAuth(s string) (omnisdk.Auth, error) {
	b := []byte(s)
	if strings.HasPrefix(s, "@") {
		f, err := os.ReadFile(strings.TrimPrefix(s, "@"))
		if err != nil {
			return omnisdk.Auth{}, err
		}
		b = f
	}
	var a omnisdk.Auth
	if err := json.Unmarshal(b, &a); err != nil {
		return omnisdk.Auth{}, fmt.Errorf("auth: parse: %w", err)
	}
	return a, nil
}

// tune holds the user-facing execution knobs.
type tune struct {
	parallelism int
	perHost     int
	retryTries  int
	retryRate   float64
	limit       int
	rowsAhead   int
	pagesAhead  int
}

// facade maps the CLI knobs onto the public facade's Tuning.
func (t tune) facade() omnisdk.Tuning {
	return omnisdk.Tuning{
		Parallelism: t.parallelism,
		MaxPerHost:  t.perHost,
		RetryTries:  t.retryTries,
		RetryRate:   t.retryRate,
		Limit:       t.limit,
		Timeout:     60 * time.Second,
		RowsAhead:   t.rowsAhead,
		PagesAhead:  t.pagesAhead,
	}
}

// exprJSON is one expression in a select list, written as exactly one of three things: a literal, a
// field of the row, or a function over further expressions.
type exprJSON struct {
	Field   string          `json:"field,omitempty"`
	Literal json.RawMessage `json:"literal,omitempty"`
	Fn      string          `json:"fn,omitempty"`
	Args    []exprJSON      `json:"args,omitempty"`
}

// selectJSON is an output column: the name it is emitted under, plus the expression inline.
type selectJSON struct {
	Out string `json:"out"`
	exprJSON
}

// parseExpr builds one expression. Exactly one form must be present: a column that named two would
// have to be resolved by a precedence rule nobody stated.
func parseExpr(e exprJSON) (omnisdk.Expression, error) {
	forms := 0
	for _, present := range []bool{e.Field != "", e.Literal != nil, e.Fn != ""} {
		if present {
			forms++
		}
	}
	switch {
	case forms == 0:
		return nil, fmt.Errorf(`expression needs one of "field", "literal" or "fn"`)
	case forms > 1:
		return nil, fmt.Errorf(`expression names more than one of "field", "literal", "fn"`)
	}
	switch {
	case e.Field != "":
		return omnisdk.NewField(e.Field), nil
	case e.Literal != nil:
		var v any
		if err := json.Unmarshal(e.Literal, &v); err != nil {
			return nil, fmt.Errorf("literal: %w", err)
		}
		return omnisdk.NewLiteral(v), nil
	}
	args := make([]omnisdk.Expression, 0, len(e.Args))
	for i, a := range e.Args {
		x, err := parseExpr(a)
		if err != nil {
			return nil, fmt.Errorf("%s argument %d: %w", e.Fn, i+1, err)
		}
		args = append(args, x)
	}
	return omnisdk.NewCall(e.Fn, args...), nil
}

// columnRef parses "<alias>.<column>".
func columnRef(s string) (query.Column, error) {
	q, c, ok := strings.Cut(s, ".")
	if !ok || q == "" || c == "" {
		return nil, fmt.Errorf("%q must be <alias>.<column>", s)
	}
	return query.NewColumn(q, c), nil
}

// runIDOr is the run id given, or one stamped from the clock: it names the run's journal, and the
// CLI chooses it where the caller has not.
func runIDOr(id string) string {
	if id != "" {
		return id
	}
	return time.Now().UTC().Format("20060102T150405Z") + "-" + rand.Text()
}
