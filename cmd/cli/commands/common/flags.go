// SPDX-License-Identifier: Apache-2.0

package common

import (
	"context"
	"time"

	"github.com/automa-saga/automa"
	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	"github.com/joomcode/errorx"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/hashgraph/solo-weaver/internal/doctor"
	"github.com/hashgraph/solo-weaver/internal/ui"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
)

// FlagDefinition defines a command-line flag typed by T.
type FlagDefinition[T any] struct {
	Name        string
	ShortName   string
	Description string
	Default     T
}

// Clone returns an independent copy of the descriptor.
// Useful when you need a local variant with a different default or description.
func (fp FlagDefinition[T]) Clone() FlagDefinition[T] {
	return FlagDefinition[T]{
		Name:        fp.Name,
		ShortName:   fp.ShortName,
		Description: fp.Description,
		Default:     fp.Default,
	}
}

// valueFrom contains the common type-switch logic to extract a value
// from the provided pflag.FlagSet.
func (fp FlagDefinition[T]) valueFrom(flags *pflag.FlagSet) (T, error) {
	var zero T
	switch any(zero).(type) {
	case string:
		v, err := flags.GetString(fp.Name)
		if err != nil {
			return zero, err
		}
		return any(v).(T), nil
	case bool:
		v, err := flags.GetBool(fp.Name)
		if err != nil {
			return zero, err
		}
		return any(v).(T), nil
	case int:
		v, err := flags.GetInt(fp.Name)
		if err != nil {
			return zero, err
		}
		return any(v).(T), nil
	case int64:
		v, err := flags.GetInt64(fp.Name)
		if err != nil {
			return zero, err
		}
		return any(v).(T), nil
	case uint:
		v, err := flags.GetUint(fp.Name)
		if err != nil {
			return zero, err
		}
		return any(v).(T), nil
	case uint64:
		v, err := flags.GetUint64(fp.Name)
		if err != nil {
			return zero, err
		}
		return any(v).(T), nil
	case time.Duration:
		v, err := flags.GetDuration(fp.Name)
		if err != nil {
			return zero, err
		}
		return any(v).(T), nil
	default:
		return zero, errorx.AssertionFailed.New("unsupported flag type: %T", zero)
	}
}

// Value resolves a flag value using the following precedence:
//  1. Local (non-persistent) flags on this command
//  2. Own persistent flags on this command (defined via SetVarP on this command directly)
//  3. Persistent flags inherited from parent/root commands (merged by Cobra via ParseFlags)
//
// Use ValueLocal() or ValueOwnPersistent() if you need strict single-scope semantics.
func (fp FlagDefinition[T]) Value(cmd *cobra.Command, args []string) (T, error) {
	var zero T
	if cmd == nil {
		return zero, errorx.IllegalArgument.New("command cannot be nil")
	}

	if args == nil {
		args = []string{}
	}

	// Step 1: try local flags (cmd.Flags() — also includes inherited persistent
	// after Cobra's mergePersistentFlags fires inside ParseFlags)
	if val, err := fp.ValueLocal(cmd, args); err == nil {
		return val, nil
	}

	// Step 2: fallback to own persistent flags (flags registered with SetVarP
	// directly on this command that may not appear in the merged cmd.Flags())
	if val, err := fp.ValueOwnPersistent(cmd, args); err == nil {
		return val, nil
	}

	return zero, errorx.IllegalArgument.New("flag %s not found in local, own-persistent, or inherited flag sets", fp.Name)
}

func (fp FlagDefinition[T]) ValueLocal(cmd *cobra.Command, args []string) (T, error) {
	if args == nil {
		args = []string{}
	}

	if err := cmd.ParseFlags(args); err != nil {
		var zero T
		return zero, errorx.InternalError.Wrap(err, "failed to parse flags for command %s", cmd.Name())
	}

	return fp.valueFrom(cmd.Flags())
}

// ValueOwnPersistent reads the value of a persistent flag defined directly on this
// command (via SetVarP). It does NOT search ancestor/parent commands.
//
// Use Value() if you want the full resolution chain (local → own persistent → inherited persistent).
// Use ValueLocal() if you want only local (non-persistent) flags on this command.
func (fp FlagDefinition[T]) ValueOwnPersistent(cmd *cobra.Command, args []string) (T, error) {
	if args == nil {
		args = []string{}
	}
	if err := cmd.ParseFlags(args); err != nil {
		var zero T
		return zero, errorx.InternalError.Wrap(err, "failed to parse flags for command %s", cmd.Name())
	}
	return fp.valueFrom(cmd.PersistentFlags())
}

// SetVarP sets up the persistent flag and exits on error.
func (fp FlagDefinition[T]) SetVarP(cmd *cobra.Command, p *T, required bool) {
	if err := fp.varP(cmd, p, required); err != nil {
		doctor.CheckErr(context.Background(), errx.WithReason(
			errorx.InternalError.Wrap(err, "failed to set flag %s", fp.Name), reasons.Internal))
	}
}

// SetVarPHidden registers the flag as a persistent flag and marks it hidden so
// it does not appear in --help. Useful for deprecated or internal-only flags
// that must still be accepted on the command line.
func (fp FlagDefinition[T]) SetVarPHidden(cmd *cobra.Command, p *T, required bool) {
	fp.SetVarP(cmd, p, required)
	if err := cmd.PersistentFlags().MarkHidden(fp.Name); err != nil {
		doctor.CheckErr(context.Background(), errx.WithReason(
			errorx.InternalError.Wrap(err, "failed to mark flag %s as hidden", fp.Name), reasons.Internal))
	}
}

// SetVar sets up the non-persistent flag and exits on error.
func (fp FlagDefinition[T]) SetVar(cmd *cobra.Command, p *T, required bool) {
	if err := fp.varNP(cmd, p, required); err != nil {
		doctor.CheckErr(context.Background(), errx.WithReason(
			errorx.InternalError.Wrap(err, "failed to set flag %s", fp.Name), reasons.Internal))
	}
}

// varP sets up a persistent flag (kept for tests/compat) by delegating to setFlagVar.
func (fp FlagDefinition[T]) varP(cmd *cobra.Command, p *T, required bool) error {
	err := fp.setFlagVar(cmd.PersistentFlags(), cmd, p)
	if err != nil {
		return err
	}

	return fp.MarkRequiredP(cmd, required)
}

// varNP sets up a non-persistent flag by delegating to setFlagVar.
func (fp FlagDefinition[T]) varNP(cmd *cobra.Command, p *T, required bool) error {
	err := fp.setFlagVar(cmd.Flags(), cmd, p)
	if err != nil {
		return err
	}

	return fp.MarkRequired(cmd, required)
}

// setFlagVar contains the common registration logic and is used to set up both persistent and non-persistent flags.
func (fp FlagDefinition[T]) setFlagVar(flags *pflag.FlagSet, cmd *cobra.Command, p *T) error {
	if p == nil {
		return errorx.IllegalArgument.New("pointer for flag %s is nil", fp.Name)
	}
	if cmd == nil {
		return errorx.IllegalArgument.New("command for flag %s is nil", fp.Name)
	}

	var zero T
	switch any(zero).(type) {
	case string:
		def := any(fp.Default).(string)
		ps, ok := any(p).(*string)
		if !ok {
			return errorx.IllegalArgument.New("expected *string for flag %s", fp.Name)
		}
		flags.StringVarP(ps, fp.Name, fp.ShortName, def, fp.Description)

	case bool:
		def := any(fp.Default).(bool)
		pb, ok := any(p).(*bool)
		if !ok {
			return errorx.IllegalArgument.New("expected *bool for flag %s", fp.Name)
		}
		flags.BoolVarP(pb, fp.Name, fp.ShortName, def, fp.Description)

	case int:
		def := any(fp.Default).(int)
		pi, ok := any(p).(*int)
		if !ok {
			return errorx.IllegalArgument.New("expected *int for flag %s", fp.Name)
		}
		flags.IntVarP(pi, fp.Name, fp.ShortName, def, fp.Description)

	case int64:
		def := any(fp.Default).(int64)
		pi64, ok := any(p).(*int64)
		if !ok {
			return errorx.IllegalArgument.New("expected *int64 for flag %s", fp.Name)
		}
		flags.Int64VarP(pi64, fp.Name, fp.ShortName, def, fp.Description)

	case uint:
		def := any(fp.Default).(uint)
		pu, ok := any(p).(*uint)
		if !ok {
			return errorx.IllegalArgument.New("expected *uint for flag %s", fp.Name)
		}
		flags.UintVarP(pu, fp.Name, fp.ShortName, def, fp.Description)

	case uint64:
		def := any(fp.Default).(uint64)
		pu64, ok := any(p).(*uint64)
		if !ok {
			return errorx.IllegalArgument.New("expected *uint64 for flag %s", fp.Name)
		}
		flags.Uint64VarP(pu64, fp.Name, fp.ShortName, def, fp.Description)

	case time.Duration:
		def := any(fp.Default).(time.Duration)
		pd, ok := any(p).(*time.Duration)
		if !ok {
			return errorx.IllegalArgument.New("expected *time.Duration for flag %s", fp.Name)
		}
		flags.DurationVarP(pd, fp.Name, fp.ShortName, def, fp.Description)

	default:
		return errorx.AssertionFailed.New("unsupported flag type: %T", zero)
	}

	return nil
}

func (fp FlagDefinition[T]) MarkRequired(cmd *cobra.Command, v bool) error {
	if v {
		err := cmd.MarkFlagRequired(fp.Name)
		if err != nil {
			return errorx.InternalError.Wrap(err, "failed to mark flag %s as required", fp.Name)
		}
	}

	return nil
}

func (fp FlagDefinition[T]) MarkRequiredP(cmd *cobra.Command, v bool) error {
	if v {
		err := cmd.MarkPersistentFlagRequired(fp.Name)
		if err != nil {
			return errorx.InternalError.Wrap(err, "failed to mark persistent flag %s as required", fp.Name)
		}
	}

	return nil
}

// CommaSplitStringsFlagDefinition defines a []string flag whose values are
// comma-split at parse time: --items a,b,c yields []string{"a", "b", "c"}.
// Backed by pflag's StringSliceVarP / GetStringSlice. Use this when each value
// is a simple token with no embedded commas.
//
// For values that themselves contain commas (e.g. a structured spec like
// "name=x,url=y"), use RepeatableStringFlagDefinition instead.
type CommaSplitStringsFlagDefinition struct {
	Name        string
	ShortName   string
	Description string
	Default     []string
}

// Clone returns an independent copy of the descriptor.
func (fp CommaSplitStringsFlagDefinition) Clone() CommaSplitStringsFlagDefinition {
	return CommaSplitStringsFlagDefinition{
		Name:        fp.Name,
		ShortName:   fp.ShortName,
		Description: fp.Description,
		Default:     append([]string(nil), fp.Default...),
	}
}

func (fp CommaSplitStringsFlagDefinition) valueFrom(flags *pflag.FlagSet) ([]string, error) {
	return flags.GetStringSlice(fp.Name)
}

// Value mirrors FlagDefinition[T].Value: local → own persistent → inherited persistent.
func (fp CommaSplitStringsFlagDefinition) Value(cmd *cobra.Command, args []string) ([]string, error) {
	if cmd == nil {
		return nil, errorx.IllegalArgument.New("command cannot be nil")
	}
	if args == nil {
		args = []string{}
	}
	if val, err := fp.ValueLocal(cmd, args); err == nil {
		return val, nil
	}
	if val, err := fp.ValueOwnPersistent(cmd, args); err == nil {
		return val, nil
	}
	return nil, errorx.IllegalArgument.New("flag %s not found in local, own-persistent, or inherited flag sets", fp.Name)
}

func (fp CommaSplitStringsFlagDefinition) ValueLocal(cmd *cobra.Command, args []string) ([]string, error) {
	if args == nil {
		args = []string{}
	}
	if err := cmd.ParseFlags(args); err != nil {
		return nil, errorx.InternalError.Wrap(err, "failed to parse flags for command %s", cmd.Name())
	}
	return fp.valueFrom(cmd.Flags())
}

func (fp CommaSplitStringsFlagDefinition) ValueOwnPersistent(cmd *cobra.Command, args []string) ([]string, error) {
	if args == nil {
		args = []string{}
	}
	if err := cmd.ParseFlags(args); err != nil {
		return nil, errorx.InternalError.Wrap(err, "failed to parse flags for command %s", cmd.Name())
	}
	return fp.valueFrom(cmd.PersistentFlags())
}

func (fp CommaSplitStringsFlagDefinition) SetVarP(cmd *cobra.Command, p *[]string, required bool) {
	if err := fp.varP(cmd, p, required); err != nil {
		doctor.CheckErr(context.Background(), errx.WithReason(
			errorx.InternalError.Wrap(err, "failed to set flag %s", fp.Name), reasons.Internal))
	}
}

func (fp CommaSplitStringsFlagDefinition) SetVarPHidden(cmd *cobra.Command, p *[]string, required bool) {
	fp.SetVarP(cmd, p, required)
	if err := cmd.PersistentFlags().MarkHidden(fp.Name); err != nil {
		doctor.CheckErr(context.Background(), errx.WithReason(
			errorx.InternalError.Wrap(err, "failed to mark flag %s as hidden", fp.Name), reasons.Internal))
	}
}

func (fp CommaSplitStringsFlagDefinition) SetVar(cmd *cobra.Command, p *[]string, required bool) {
	if err := fp.varNP(cmd, p, required); err != nil {
		doctor.CheckErr(context.Background(), errx.WithReason(
			errorx.InternalError.Wrap(err, "failed to set flag %s", fp.Name), reasons.Internal))
	}
}

func (fp CommaSplitStringsFlagDefinition) varP(cmd *cobra.Command, p *[]string, required bool) error {
	if err := fp.setFlagVar(cmd.PersistentFlags(), cmd, p); err != nil {
		return err
	}
	return fp.MarkRequiredP(cmd, required)
}

func (fp CommaSplitStringsFlagDefinition) varNP(cmd *cobra.Command, p *[]string, required bool) error {
	if err := fp.setFlagVar(cmd.Flags(), cmd, p); err != nil {
		return err
	}
	return fp.MarkRequired(cmd, required)
}

func (fp CommaSplitStringsFlagDefinition) setFlagVar(flags *pflag.FlagSet, cmd *cobra.Command, p *[]string) error {
	if p == nil {
		return errorx.IllegalArgument.New("pointer for flag %s is nil", fp.Name)
	}
	if cmd == nil {
		return errorx.IllegalArgument.New("command for flag %s is nil", fp.Name)
	}
	def := fp.Default
	if def == nil {
		def = []string{}
	}
	flags.StringSliceVarP(p, fp.Name, fp.ShortName, def, fp.Description)
	return nil
}

func (fp CommaSplitStringsFlagDefinition) MarkRequired(cmd *cobra.Command, v bool) error {
	if v {
		if err := cmd.MarkFlagRequired(fp.Name); err != nil {
			return errorx.InternalError.Wrap(err, "failed to mark flag %s as required", fp.Name)
		}
	}
	return nil
}

func (fp CommaSplitStringsFlagDefinition) MarkRequiredP(cmd *cobra.Command, v bool) error {
	if v {
		if err := cmd.MarkPersistentFlagRequired(fp.Name); err != nil {
			return errorx.InternalError.Wrap(err, "failed to mark persistent flag %s as required", fp.Name)
		}
	}
	return nil
}

// RepeatableStringFlagDefinition defines a []string flag whose values are
// collected from repeated --flag occurrences without comma-splitting: each
// --item v contributes one element verbatim, so values that themselves contain
// commas (e.g. structured specs like "name=x,url=y") are preserved.
// Backed by pflag's StringArrayVarP / GetStringArray.
type RepeatableStringFlagDefinition struct {
	Name        string
	ShortName   string
	Description string
	Default     []string
}

// Clone returns an independent copy of the descriptor.
func (fp RepeatableStringFlagDefinition) Clone() RepeatableStringFlagDefinition {
	return RepeatableStringFlagDefinition{
		Name:        fp.Name,
		ShortName:   fp.ShortName,
		Description: fp.Description,
		Default:     append([]string(nil), fp.Default...),
	}
}

func (fp RepeatableStringFlagDefinition) valueFrom(flags *pflag.FlagSet) ([]string, error) {
	return flags.GetStringArray(fp.Name)
}

// Value mirrors FlagDefinition[T].Value: local → own persistent → inherited persistent.
func (fp RepeatableStringFlagDefinition) Value(cmd *cobra.Command, args []string) ([]string, error) {
	if cmd == nil {
		return nil, errorx.IllegalArgument.New("command cannot be nil")
	}
	if args == nil {
		args = []string{}
	}
	if val, err := fp.ValueLocal(cmd, args); err == nil {
		return val, nil
	}
	if val, err := fp.ValueOwnPersistent(cmd, args); err == nil {
		return val, nil
	}
	return nil, errorx.IllegalArgument.New("flag %s not found in local, own-persistent, or inherited flag sets", fp.Name)
}

func (fp RepeatableStringFlagDefinition) ValueLocal(cmd *cobra.Command, args []string) ([]string, error) {
	if args == nil {
		args = []string{}
	}
	if err := cmd.ParseFlags(args); err != nil {
		return nil, errorx.InternalError.Wrap(err, "failed to parse flags for command %s", cmd.Name())
	}
	return fp.valueFrom(cmd.Flags())
}

func (fp RepeatableStringFlagDefinition) ValueOwnPersistent(cmd *cobra.Command, args []string) ([]string, error) {
	if args == nil {
		args = []string{}
	}
	if err := cmd.ParseFlags(args); err != nil {
		return nil, errorx.InternalError.Wrap(err, "failed to parse flags for command %s", cmd.Name())
	}
	return fp.valueFrom(cmd.PersistentFlags())
}

func (fp RepeatableStringFlagDefinition) SetVarP(cmd *cobra.Command, p *[]string, required bool) {
	if err := fp.varP(cmd, p, required); err != nil {
		doctor.CheckErr(context.Background(), errx.WithReason(
			errorx.InternalError.Wrap(err, "failed to set flag %s", fp.Name), reasons.Internal))
	}
}

func (fp RepeatableStringFlagDefinition) SetVarPHidden(cmd *cobra.Command, p *[]string, required bool) {
	fp.SetVarP(cmd, p, required)
	if err := cmd.PersistentFlags().MarkHidden(fp.Name); err != nil {
		doctor.CheckErr(context.Background(), errx.WithReason(
			errorx.InternalError.Wrap(err, "failed to mark flag %s as hidden", fp.Name), reasons.Internal))
	}
}

func (fp RepeatableStringFlagDefinition) SetVar(cmd *cobra.Command, p *[]string, required bool) {
	if err := fp.varNP(cmd, p, required); err != nil {
		doctor.CheckErr(context.Background(), errx.WithReason(
			errorx.InternalError.Wrap(err, "failed to set flag %s", fp.Name), reasons.Internal))
	}
}

func (fp RepeatableStringFlagDefinition) varP(cmd *cobra.Command, p *[]string, required bool) error {
	if err := fp.setFlagVar(cmd.PersistentFlags(), cmd, p); err != nil {
		return err
	}
	return fp.MarkRequiredP(cmd, required)
}

func (fp RepeatableStringFlagDefinition) varNP(cmd *cobra.Command, p *[]string, required bool) error {
	if err := fp.setFlagVar(cmd.Flags(), cmd, p); err != nil {
		return err
	}
	return fp.MarkRequired(cmd, required)
}

func (fp RepeatableStringFlagDefinition) setFlagVar(flags *pflag.FlagSet, cmd *cobra.Command, p *[]string) error {
	if p == nil {
		return errorx.IllegalArgument.New("pointer for flag %s is nil", fp.Name)
	}
	if cmd == nil {
		return errorx.IllegalArgument.New("command for flag %s is nil", fp.Name)
	}
	flags.StringArrayVarP(p, fp.Name, fp.ShortName, fp.Default, fp.Description)
	return nil
}

func (fp RepeatableStringFlagDefinition) MarkRequired(cmd *cobra.Command, v bool) error {
	if v {
		if err := cmd.MarkFlagRequired(fp.Name); err != nil {
			return errorx.InternalError.Wrap(err, "failed to mark flag %s as required", fp.Name)
		}
	}
	return nil
}

func (fp RepeatableStringFlagDefinition) MarkRequiredP(cmd *cobra.Command, v bool) error {
	if v {
		if err := cmd.MarkPersistentFlagRequired(fp.Name); err != nil {
			return errorx.InternalError.Wrap(err, "failed to mark persistent flag %s as required", fp.Name)
		}
	}
	return nil
}

// CountFlagDefinition defines a count-style persistent flag (e.g. -V -V → 2).
// It is separate from FlagDefinition[int] because pflag registers count flags with
// type "count" and requires CountVarP/GetCount rather than IntVarP/GetInt.
type CountFlagDefinition struct {
	Name        string
	ShortName   string
	Description string
}

// SetVarP registers the flag as a persistent count flag on the given command.
func (f CountFlagDefinition) SetVarP(cmd *cobra.Command, p *int) {
	cmd.PersistentFlags().CountVarP(p, f.Name, f.ShortName, f.Description)
}

// Value reads the current count value from the command's merged flag set.
func (f CountFlagDefinition) Value(cmd *cobra.Command, args []string) (int, error) {
	if args == nil {
		args = []string{}
	}
	if err := cmd.ParseFlags(args); err != nil {
		return 0, errorx.InternalError.Wrap(err, "failed to parse flags for command %s", cmd.Name())
	}
	return cmd.Flags().GetCount(f.Name)
}

// GetExecutionMode determines the execution mode based on the provided flags.
// It ensures that only one of the flags is set; otherwise, it returns an error.
// The precedence is as follows:
// 1. continueOnErr
// 2. rollbackOnErr
// 3. stopOnErr (default)
func GetExecutionMode(continueOnErr bool, stopOnErr bool, rollbackOnErr bool) (automa.TypeMode, error) {
	// validate only one flag is set
	count := 0
	if continueOnErr {
		count++
	}
	if stopOnErr {
		count++
	}
	if rollbackOnErr {
		count++
	}

	if count > 1 {
		return automa.StopOnError, errorx.IllegalArgument.New("only one of execution mode can be set; "+
			"found continue-on-error: %t, stop-on-error: %t, rollback-on-error: %t", continueOnErr, stopOnErr, rollbackOnErr)
	}

	// determine execution mode
	if continueOnErr {
		return automa.ContinueOnError, nil
	} else if rollbackOnErr {
		return automa.RollbackOnError, nil
	} else {
		return automa.StopOnError, nil
	}
}

// RootFlags contains the flags registered on the root command and available
// to every subcommand via persistent inheritance.
type RootFlags struct {
	Config             string
	Force              bool
	SkipHardwareChecks bool
	LogLevel           string
}

// ExtractRootFlags extracts the flags registered on the root command.
// Config and logging are already initialized by root.go's initConfig (via cobra.OnInitialize).
func ExtractRootFlags(cmd *cobra.Command, args []string, flags *RootFlags) error {
	var err error

	flags.Config, err = FlagConfig().Value(cmd, args)
	if err != nil {
		return errorx.IllegalArgument.Wrap(err, "failed to get config flag")
	}

	flags.Force, err = FlagForce().Value(cmd, args)
	if err != nil {
		return errorx.IllegalArgument.Wrap(err, "failed to get force flag")
	}

	flags.SkipHardwareChecks, err = FlagSkipHardwareChecks().Value(cmd, args)
	if err != nil {
		return errorx.IllegalArgument.Wrap(err, "failed to get skip-hardware-checks flag")
	}

	flags.LogLevel, err = FlagLogLevel().Value(cmd, args)
	if err != nil {
		return errorx.IllegalArgument.Wrap(err, "failed to get log-level flag")
	}

	logx.As().Info().Any("root-flags", flags).Msg("Extracted root command flags")
	return nil
}

// ExtractDriftGuardFlags sets the CommonInputs fields the BLL's drift guard
// reads: --force, --override-drift (false on a command that does not register
// it), and whether the run is non-interactive (--non-interactive or --output json).
func ExtractDriftGuardFlags(cmd *cobra.Command, args []string, in *models.CommonInputs) error {
	force, err := FlagForce().Value(cmd, args)
	if err != nil {
		return errx.WithReason(errorx.InternalError.Wrap(err, "failed to get force flag"), reasons.Internal)
	}

	override := false
	if cmd.Flags().Lookup(FlagOverrideDrift().Name) != nil {
		if override, err = FlagOverrideDrift().Value(cmd, args); err != nil {
			return errx.WithReason(errorx.InternalError.Wrap(err, "failed to get override-drift flag"), reasons.Internal)
		}
	}

	in.Force, in.OverrideDrift, in.NonInteractive = force, override, ui.NonInteractive
	return nil
}

func DetectShortNameCollisions(root *cobra.Command) bool {
	found := false

	var walk func(cmd *cobra.Command, inherited map[string]string)
	walk = func(cmd *cobra.Command, inherited map[string]string) {
		// Collect this command's own flags (local + persistent)
		own := map[string]string{}

		// Build a set of own persistent flag names first.
		// cobra's MarkFlagsMutuallyExclusive calls mergePersistentFlags() internally,
		// which merges a command's own persistent flags into cmd.Flags(). Without this
		// guard, a persistent flag (e.g. --node-type/-n) would be visited twice —
		// once by cmd.Flags() and once by cmd.PersistentFlags() — producing a false
		// shortname collision.
		// NOTE: do NOT use LocalNonPersistentFlags() here — it calls LocalFlags() →
		// mergePersistentFlags(), which panics when a parent persistent flag has the
		// same shortname as a child local flag (the exact collision we want to detect).
		persistentNames := map[string]struct{}{}
		cmd.PersistentFlags().VisitAll(func(f *pflag.Flag) {
			persistentNames[f.Name] = struct{}{}
		})

		cmd.Flags().VisitAll(func(f *pflag.Flag) {
			if f.Shorthand == "" {
				return
			}
			// Skip flags covered by the PersistentFlags pass below to avoid
			// double-counting after mergePersistentFlags() has been called.
			if _, isPersistent := persistentNames[f.Name]; isPersistent {
				return
			}
			// After a parse, cobra has merged the ancestors' persistent flags into
			// cmd.Flags() too; they are inherited, not this command's own.
			if isAncestorPersistentFlag(cmd, f) {
				return
			}
			key := cmd.Name() + ":" + f.Name
			if existing, ok := own[f.Shorthand]; ok {
				// two flags on same command share a shorthand
				found = true
				logx.As().Warn().Msgf("flag short name '-%s' collision on same command: %s vs %s", f.Shorthand, existing, key)
			}
			own[f.Shorthand] = key
		})

		cmd.PersistentFlags().VisitAll(func(f *pflag.Flag) {
			if f.Shorthand == "" {
				return
			}
			key := cmd.Name() + "(persistent):" + f.Name
			if existing, ok := own[f.Shorthand]; ok {
				found = true
				logx.As().Warn().Msgf("flag short name '-%s' collision on same command: %s vs %s", f.Shorthand, existing, key)
			}
			own[f.Shorthand] = key
		})

		// Check own flags against what is inherited from ancestors
		for short, ownKey := range own {
			if inheritedKey, ok := inherited[short]; ok {
				found = true
				logx.As().Warn().Msgf("flag short name '-%s' collision with inherited flag: %s shadows %s", short, ownKey, inheritedKey)
			}
		}

		// Build inherited map for children: add this command's persistent flags
		childInherited := make(map[string]string, len(inherited))
		for k, v := range inherited {
			childInherited[k] = v
		}
		cmd.PersistentFlags().VisitAll(func(f *pflag.Flag) {
			if f.Shorthand != "" {
				childInherited[f.Shorthand] = cmd.Name() + "(persistent):" + f.Name
			}
		})

		for _, c := range cmd.Commands() {
			walk(c, childInherited)
		}
	}

	walk(root, map[string]string{})
	return found
}

// isAncestorPersistentFlag reports whether f is the same flag as one an ancestor of
// cmd declares as persistent. A child flag of the same name is a different flag.
func isAncestorPersistentFlag(cmd *cobra.Command, f *pflag.Flag) bool {
	for p := cmd.Parent(); p != nil; p = p.Parent() {
		if p.PersistentFlags().Lookup(f.Name) == f {
			return true
		}
	}
	return false
}
