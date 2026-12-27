// taskonimo-agent takes the tasks a person gives to their agent in Taskonimo and starts their own
// AI agents on them, on their own computer.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/Taskonimo/taskonimo-agent/internal/helper"
)

const usage = `taskonimo-agent takes the tasks you give to your agent in Taskonimo.

  taskonimo-agent connect [--server URL]   connect the project in this folder
  taskonimo-agent status                   show the connection and the current tasks
  taskonimo-agent enable AGENT             let an agent do your tasks here
  taskonimo-agent disable AGENT            no longer let it
                                           with --project: only for the project in this folder
  taskonimo-agent run                      work in the foreground
  taskonimo-agent disconnect               stop and forget the connection
  taskonimo-agent version
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil {
		if !errors.Is(err, helper.ErrTold) {
			fmt.Fprintln(os.Stderr, "taskonimo-agent:", err)
		}
		stop()
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string) error {
	if len(args) == 0 {
		fmt.Print(usage)
		return nil
	}
	flags := flag.NewFlagSet(args[0], flag.ContinueOnError)
	server := flags.String("server", "", "the address of Taskonimo")
	project := flags.Bool("project", false, "only for the project in this folder")
	if err := flags.Parse(args[1:]); err != nil {
		return helper.ErrTold
	}
	agent := flags.Arg(0)
	if flags.NArg() > 1 { // what stands after the agent
		if err := flags.Parse(flags.Args()[1:]); err != nil {
			return helper.ErrTold
		}
	}
	if args[0] == "version" {
		fmt.Println(helper.Version)
		return nil
	}
	home, err := helper.FindHome()
	if err != nil {
		return err
	}
	program, err := os.Executable()
	if err != nil {
		return err
	}
	folder, err := os.Getwd()
	if err != nil {
		return err
	}
	setup := helper.Setup{
		Home: home, Out: os.Stdout, Folder: folder, Program: program, Open: helper.OpenPage,
		Service: func(ctx context.Context) (string, error) { return helper.InstallService(ctx, program, home) },
	}
	switch args[0] {
	case "connect":
		return setup.Connect(ctx, *server)
	case "status":
		return setup.Status(ctx)
	case "enable", "disable":
		return setup.Switch(ctx, agent, args[0] == "enable", *project)
	case "disconnect":
		return setup.Disconnect(ctx, helper.RemoveService)
	case "run":
		return work(ctx, home)
	}
	fmt.Print(usage)
	return helper.ErrTold
}

func work(ctx context.Context, home helper.Home) error {
	c, err := home.LoadConfig()
	if err != nil {
		return err
	}
	if c.Token == "" {
		fmt.Fprintln(os.Stderr, "This computer is not connected to Taskonimo.")
		return nil // success: the service must not try again and again
	}
	release, err := home.Lock()
	if err != nil {
		return err
	}
	defer release()
	log, err := openLog(filepath.Join(string(home), "agent.log"))
	if err != nil {
		return err
	}
	logger := slog.New(slog.NewTextHandler(log, nil))
	logger.Info("started", "version", helper.Version, "server", c.Server)
	err = helper.NewHelper(home, c, logger).Run(ctx)
	if errors.Is(err, helper.ErrRevoked) {
		logger.Info("this computer was disconnected in Taskonimo; to use it again, run the command from the page \"AI agents\"")
		// A new connection may have been made meanwhile.
		now, err := home.LoadConfig()
		if err != nil || now.Token != c.Token {
			return err
		}
		now.Token = ""
		return home.SaveConfig(now)
	}
	return err
}

// openLog keeps the last log of 5 MB and the one before it. In a terminal it is shown too.
func openLog(path string) (io.Writer, error) {
	if info, err := os.Stat(path); err == nil && info.Size() > 5<<20 {
		_ = os.Rename(path, path+".old")
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if info, err := os.Stderr.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
		return io.MultiWriter(f, os.Stderr), nil
	}
	return f, nil
}
