// SPDX-License-Identifier: Apache-2.0

package keys

import (
	"fmt"
	"strings"

	"github.com/automa-saga/errx"
	"github.com/automa-saga/logx"
	cnkeys "github.com/hashgraph/solo-weaver/internal/consensus/keys"
	corekeys "github.com/hashgraph/solo-weaver/pkg/consensus/keys"
	"github.com/hashgraph/solo-weaver/pkg/models"
	"github.com/hashgraph/solo-weaver/pkg/reasons"
	"github.com/joomcode/errorx"
	"github.com/spf13/cobra"
)

var (
	readInitGrpcFlags func() (corekeys.GrpcOptions, error)

	flagInitKeysDir   string
	flagInitIdentity  string
	flagInitMachineID string
	flagInitOverwrite bool

	initSelectors func() cnkeys.Selectors

	initCmd = &cobra.Command{
		Args:  cobra.NoArgs,
		Use:   "init",
		Short: "Generate a node's key material and create its secrets in one step",
		Long: "One-shot convenience for a node whose id is already known (genesis / known assignment): " +
			"generate the key material into --keys-dir, then create the per-node Kubernetes secrets from it. " +
			"Equivalent to `keys generate` followed by `keys import --node-id N`, reusing the same code paths.\n\n" +
			"For a DAB join the node-id is not known until the network assigns it, so use `keys generate` " +
			"(node-id-free) then `keys import` separately instead.\n\n" +
			"The admin key is not generated: create it in an external wallet and save its public key (hex) as " +
			"admin.pub in --keys-dir before running init. With no selector flag, the admin secret is created " +
			"only when admin.pub exists; pass --admin to require it.",
		RunE: runInit,
	}
)

func init() {
	initSelectors = addSelectorFlags(initCmd)
	initCmd.Flags().StringVar(&flagInitKeysDir, "keys-dir", models.Paths().ConsensusKeysDir, "Directory for this node's generated key material; make it node-specific")
	initCmd.Flags().StringVar(&flagInitIdentity, "identity", "", "Optional human-readable label recorded in the gossip certificate OU/SAN")
	initCmd.Flags().StringVar(&flagInitMachineID, "machine-id", "", "Override the gossip certificate CN; defaults to the host machine UUID (/etc/machine-id)")
	readInitGrpcFlags = addGrpcFlags(initCmd)
	initCmd.Flags().BoolVar(&flagInitOverwrite, "overwrite", false, "Replace existing key files in --keys-dir with new keys, and any same-named secret whose content differs. This gives the node a new network identity and a new gRPC certificate hash")
}

func runInit(cmd *cobra.Command, _ []string) error {
	if strings.TrimSpace(flagInitKeysDir) == "" {
		return errx.Decorate(
			errorx.IllegalArgument.New("--keys-dir must not be empty"),
			reasons.InvalidArgument,
			"pass --keys-dir <dir> (a node-specific directory) for the generated key material")
	}

	grpcOpts, err := readInitGrpcFlags()
	if err != nil {
		return err
	}

	namespace, err := requireNamespace(cmd)
	if err != nil {
		return err
	}
	nodeID, err := requireNodeID(cmd)
	if err != nil {
		return err
	}

	selectors := initSelectors()

	// 1. Generate into --keys-dir (same path as `keys generate`). Idempotent:
	// existing key types are kept unless --overwrite, so re-running init is safe.
	toGen, need := planGeneration(cmd, flagInitKeysDir, selectors, flagInitOverwrite)
	if need {
		set, err := cnkeys.Generate(cnkeys.GenerateOptions{
			Selectors: toGen,
			Identity:  flagInitIdentity,
			MachineID: flagInitMachineID,
			Grpc:      grpcOpts,
		})
		if err != nil {
			return errx.Decorate(err, reasons.Internal)
		}
		if err := set.WriteToDir(flagInitKeysDir); err != nil {
			return writeKeysError(err, flagInitKeysDir,
				fmt.Sprintf("The keys were not imported; once the disk is checked, run '%s'",
					importCommand(flagInitKeysDir, namespace, nodeID, selectors, flagInitOverwrite)))
		}
	}

	// 2. Import from --keys-dir (same path as `keys import`).
	client, err := newSecretClient(cmd.Context())
	if err != nil {
		return errx.Decorate(
			errorx.IllegalState.Wrap(err, "connect to the Kubernetes cluster"),
			reasons.PreconditionNotMet,
			"ensure a cluster is reachable (KUBECONFIG or in-cluster config)")
	}
	res, err := cnkeys.Import(cmd.Context(), client, cnkeys.ImportOptions{
		Namespace: namespace,
		NodeId:    nodeID,
		FromDir:   flagInitKeysDir,
		Selectors: selectors,
		Overwrite: flagInitOverwrite,
	})
	if err != nil {
		return errx.Decorate(err, reasons.Internal,
			fmt.Sprintf("the key material was generated in %q; re-run `keys import` from there once the cause is fixed", flagInitKeysDir))
	}

	logx.As().Info().Str("namespace", namespace).Int64("nodeId", nodeID).Str("keysDir", flagInitKeysDir).Strs("secrets", res.Applied).Msg("Initialized consensus node keys")

	cmd.Printf("Initialized key material for node%d in namespace %s\n", nodeID, namespace)
	cmd.Printf("  generated in: %s\n", flagInitKeysDir)
	for _, name := range res.Applied {
		cmd.Printf("  secret/%s\n", name)
	}
	for _, name := range res.Skipped {
		cmd.Printf("  secret/%s (already up to date)\n", name)
	}
	// Only when the admin key was selected: `--tls` alone never imports it.
	if (selectors.Admin || !selectors.Any()) && !hasAdminSecret(res) {
		cmd.Println("No admin public key was imported: save it from your wallet as " + cnkeys.FileAdminPublic + " in --keys-dir, then run `keys import --admin`.")
	}
	return nil
}

// hasAdminSecret reports whether the admin public key secret was among the secrets handled.
func hasAdminSecret(res *cnkeys.ImportResult) bool {
	for _, names := range [][]string{res.Applied, res.Relabeled, res.Skipped} {
		for _, n := range names {
			if strings.Contains(n, "-admin-pubkey-") {
				return true
			}
		}
	}
	return false
}

// importCommand is the `keys import` command that finishes an init stopped
// before its import: same directory, node, key types and --overwrite.
func importCommand(keysDir, namespace string, nodeID int64, sel cnkeys.Selectors, overwrite bool) string {
	cmd := fmt.Sprintf("solo-provisioner consensus keys import --experimental --keys-dir %s --namespace %s --node-id %d",
		keysDir, namespace, nodeID)
	if sel.Gossip {
		cmd += " --gossip"
	}
	if sel.Grpc {
		cmd += " --tls"
	}
	if sel.Admin {
		cmd += " --admin"
	}
	if overwrite {
		cmd += " --overwrite"
	}
	return cmd
}
