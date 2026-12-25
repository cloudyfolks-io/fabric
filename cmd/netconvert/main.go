// netconvert moves a cluster from the low-level network kinds to the public network API.
//
//	netconvert plan -dump DIR [-mapping FILE] [-overrides FILE] -out DIR
//	netconvert apply -plan DIR [-dry-run]
//	netconvert cleanup [-confirm]
//
// plan is offline. apply and cleanup use the kubeconfig of KUBECONFIG.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/cloudyfolks-io/fabric/pkg/netconvert"
)

var errUsage = errors.New("usage: netconvert plan|apply|cleanup [flags]")

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, "netconvert:", err)
		stop()
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errUsage
	}
	flags := flag.NewFlagSet("netconvert "+args[0], flag.ContinueOnError)
	switch args[0] {
	case "plan":
		dump := flags.String("dump", "", "directory with the objects of the cluster")
		mapping := flags.String("mapping", "", "mapping file of the move: projects[].namespace and externalID")
		overrides := flags.String("overrides", "", "decisions about single objects: namespaces, accept, defaultExternalNetwork")
		dir := flags.String("out", "", "empty directory for the plan")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		if *dump == "" || *dir == "" {
			return errors.New("plan needs -dump and -out")
		}
		return plan(out, *dump, *mapping, *overrides, *dir)
	case "apply":
		dir := flags.String("plan", "", "directory of a plan")
		dryRun := flags.Bool("dry-run", false, "let the API server check the objects and keep nothing")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		p, err := netconvert.ReadPlan(*dir)
		if err != nil {
			return err
		}
		c, err := newClient()
		if err != nil {
			return err
		}
		done, err := netconvert.Apply(ctx, c, p, netconvert.ApplyOptions{DryRun: *dryRun})
		fmt.Fprintf(out, "created %d, completed %d, unchanged %d\n", done.Created, done.Completed, done.Unchanged)
		return err
	case "cleanup":
		confirm := flags.Bool("confirm", false, "remove, do not only list")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		c, err := newClient()
		if err != nil {
			return err
		}
		removed, err := netconvert.Cleanup(ctx, c, *confirm)
		verb := "would remove"
		if *confirm {
			verb = "removed"
		}
		for _, r := range removed {
			fmt.Fprintf(out, "%s the CRD %s and its %d objects\n", verb, r.CRD, r.Objects)
		}
		return err
	}
	return errUsage
}

func plan(out io.Writer, dumpDir, mappingFile, overridesFile, dir string) error {
	dump, err := netconvert.ReadDump(dumpDir)
	if err != nil {
		return err
	}
	mapping, overrides, err := netconvert.ReadMapping(mappingFile, overridesFile)
	if err != nil {
		return err
	}
	p, err := netconvert.Convert(dump, netconvert.Options{Mapping: mapping, Overrides: overrides})
	if err != nil {
		return err
	}
	if err := p.Write(dir); err != nil {
		return err
	}
	fmt.Fprintf(out, "%d objects, %d skipped, %d blocked\n", len(p.Objects), len(p.Report.Skipped), len(p.Report.Blocked))
	if len(p.Report.Blocked) != 0 {
		return fmt.Errorf("blocked findings are listed in %s; apply refuses this plan", netconvert.ReportFile)
	}
	return nil
}

func newClient() (client.Client, error) {
	scheme := runtime.NewScheme()
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	config, err := ctrl.GetConfig()
	if err != nil {
		return nil, err
	}
	return client.New(config, client.Options{Scheme: scheme})
}
