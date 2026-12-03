// Command kubectl-sip is a kubectl plugin for the edge. One subcommand so far:
//
//	kubectl sip route <kamailiocluster> --number <user> [--from <peer>] [-n <namespace>]
//
// says which SIPRoute rule a call to that number (or name) from that Peer would take, before any call is placed, and
// what it would do: the backends in failover order, the rewritten number and the headers, or the refusal. It reads
// the route and dialplan tables the operator wrote for the cluster and walks them as Kamailio does (package
// siproute), so its answer is the tables' own; status.tables says whether every pod holds them yet. Put it on the
// PATH as kubectl-sip (go build -o ~/bin/kubectl-sip ./cmd/kubectl-sip).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sipv1alpha1 "github.com/spiegela/freeswitch-operator/api/v1alpha1"
	"github.com/spiegela/freeswitch-operator/internal/siproute"
)

func main() {
	if len(os.Args) < 3 || os.Args[1] != "route" {
		fmt.Fprintln(os.Stderr, "usage: kubectl sip route <kamailiocluster> --number <user> [--from <peer>]"+
			" [-n <namespace>] [--context <name>] [--kubeconfig <file>]")
		os.Exit(2)
	}
	fs := flag.NewFlagSet("route", flag.ExitOnError)
	number := fs.String("number", "", "the called user: a number as Kamailio sees it (E.164) or a name")
	from := fs.String("from", "", "the Peer the call comes from (none for an untagged source)")
	ns := fs.String("n", "", "namespace (default: the kubeconfig context's)")
	fs.StringVar(ns, "namespace", "", "namespace")
	kubeconfig := fs.String("kubeconfig", "", "kubeconfig file (default: kubectl's)")
	kubecontext := fs.String("context", "", "kubeconfig context (default: the current one)")
	_ = fs.Parse(os.Args[3:])
	if *number == "" {
		fmt.Fprintln(os.Stderr, "kubectl sip route: --number is required")
		os.Exit(2)
	}
	err := run(context.Background(), os.Stdout, os.Args[2], *number, *from, *ns, *kubeconfig, *kubecontext)
	if err != nil {
		fmt.Fprintln(os.Stderr, "kubectl sip route:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, w io.Writer, name, number, from, ns, kubeconfig, kubecontext string) error {
	rules := clientcmd.NewDefaultClientConfigLoadingRules()
	rules.ExplicitPath = kubeconfig
	overrides := &clientcmd.ConfigOverrides{CurrentContext: kubecontext}
	cc := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(rules, overrides)
	if ns == "" {
		var err error
		if ns, _, err = cc.Namespace(); err != nil {
			return err
		}
	}
	cfg, err := cc.ClientConfig()
	if err != nil {
		return err
	}
	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = sipv1alpha1.AddToScheme(scheme)
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		return err
	}
	var kc sipv1alpha1.KamailioCluster
	if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name}, &kc); err != nil {
		return err
	}
	var cm corev1.ConfigMap
	if err := c.Get(ctx, types.NamespacedName{Namespace: ns, Name: name + "-kamailio-dispatcher"}, &cm); err != nil {
		return fmt.Errorf("the cluster's tables: %w", err)
	}
	out, err := explain(&kc, cm.Data, number, from)
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, out)
	return err
}

// explain says what the cluster's tables do with a call to number from peer.
func explain(kc *sipv1alpha1.KamailioCluster, tables map[string]string, number, peer string) (string, error) {
	route, ok := tables["route"]
	if !ok {
		return "", errors.New("the operator hasn't written a route table for this cluster (an older operator?)")
	}
	table := siproute.ParseHTable(route)
	fleet := map[string]string{}
	var dispatch []string
	for _, s := range kc.Status.Sets {
		fleet[strconv.Itoa(int(s.SetID))] = s.FreeswitchCluster
		dispatch = append(dispatch, s.FreeswitchCluster)
	}
	var b strings.Builder
	from := ""
	if peer != "" {
		from = " from " + peer
	}
	id, key, ok := siproute.Lookup(table, peer, number)
	if !ok {
		fmt.Fprintf(&b, "%s%s: no route matches; spec.dispatch: %s\n", number, from, orNone(dispatch))
	} else {
		fmt.Fprintf(&b, "%s%s: %s (%s)\n", number, from, id, describeKey(key))
		explainRule(&b, table, tables["dialplan"], fleet, id, number)
	}
	b.WriteString(syncState(kc))
	return b.String(), nil
}

func explainRule(b *strings.Builder, table map[string]string, dialplan string, fleet map[string]string,
	id, number string) {
	if code := table[siproute.RuleKey(id, "reject")]; code != "" {
		fmt.Fprintf(b, "  refused: %s %s\n", code, table[siproute.RuleKey(id, "reason")])
		return
	}
	if dp := table[siproute.RuleKey(id, "dp")]; dp != "" {
		if r, ok := siproute.ParseDialplan(dialplan)[dp]; ok {
			if n, err := siproute.Rewrite(r.Regex, r.Replacement, number); err == nil {
				fmt.Fprintf(b, "  number: %s (%s -> %s)\n", n, r.Regex, r.Replacement)
			}
		}
	}
	headers := []string{"X-Edge-Route: " + id}
	for i := 0; ; i++ {
		h, ok := table[siproute.RuleKey(id, "h::"+strconv.Itoa(i))]
		if !ok {
			break
		}
		headers = append(headers, h)
	}
	fmt.Fprintf(b, "  headers: %s\n", strings.Join(headers, "; "))
	var backends []string
	for part := range strings.SplitSeq(table[siproute.RuleKey(id, "ds")], ";") {
		set, _, _ := strings.Cut(part, "=")
		if f, ok := fleet[set]; ok {
			backends = append(backends, f)
		} else if set != "" {
			backends = append(backends, "set "+set)
		}
	}
	fmt.Fprintf(b, "  backends, in failover order: %s\n", orNone(backends))
}

// describeKey says which kind of match a key is.
func describeKey(key string) string {
	parts := strings.Split(key, "::") // in, scope, u|p, value
	if len(parts) != 4 {
		return key
	}
	what := "number prefix " + parts[3]
	if parts[2] == "u" {
		what = "exact user " + parts[3]
	}
	if parts[1] != siproute.AnyPeer {
		what += " from " + parts[1]
	}
	return what
}

// syncState says whether every ready pod holds the route tables the answer came from.
func syncState(kc *sipv1alpha1.KamailioCluster) string {
	for _, t := range kc.Status.Tables {
		if (t.Name == "route" || t.Name == "dialplan") && t.ReloadedHash != t.Hash {
			return "  tables: written, not yet reloaded on every pod (the answer is what they will do)\n"
		}
	}
	return fmt.Sprintf("  tables: reloaded on every ready pod (%d/%d ready)\n",
		kc.Status.ReadyReplicas, kc.Status.Replicas)
}

func orNone(s []string) string {
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, ", ")
}
