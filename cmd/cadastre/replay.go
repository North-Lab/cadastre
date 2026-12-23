package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/North-Lab/cadastre/internal/addresses"
	"github.com/North-Lab/cadastre/internal/replay"
)

const (
	dnsPort         = 53
	maxReplayRate   = 1000
	differencesCode = 3
)

func replayCommand(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("cadastre replay", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() {
		fmt.Fprint(stderr, "usage: cadastre replay -old ADDRESS -new ADDRESS [FLAGS] FILE...\n\nEach file is CSV with the columns Domain and Type.\n\n")
		flags.PrintDefaults()
	}
	old := flags.String("old", "", "the `address` of the DNS server in use now, such as 192.0.2.2 or 192.0.2.2:5353")
	new := flags.String("new", "", "the `address` of the DNS server that will replace it")
	acceptFile := flags.String("accept", "", "a `file` with accepted differences to leave out")
	rate := flags.Int("rate", 8, fmt.Sprintf("the most `questions` to ask each server in a second, up to %d", maxReplayRate))
	timeout := flags.Duration("timeout", 5*time.Second, "how `long` to wait for an answer, twice")
	showExpected := flags.Bool("show-expected", false, "also list the expected differences")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	servers := replay.Servers{Rate: *rate, Timeout: *timeout}
	err := func() (err error) {
		if servers.Old, err = addresses.ParseServer(*old, dnsPort); err != nil {
			return fmt.Errorf("-old: %w", err)
		}
		if servers.New, err = addresses.ParseServer(*new, dnsPort); err != nil {
			return fmt.Errorf("-new: %w", err)
		}
		switch {
		case servers.Old == servers.New:
			return errors.New("-old and -new are the same server")
		case *rate < 1 || *rate > maxReplayRate:
			return fmt.Errorf("-rate is not between 1 and %d", maxReplayRate)
		case *timeout <= 0:
			return errors.New("-timeout is not above 0")
		case flags.NArg() == 0:
			return errors.New("name at least one file with captured queries")
		}
		return nil
	}()
	if err != nil {
		fmt.Fprintf(stderr, "cadastre replay: %v\n", err)
		return 2
	}
	count, err := runReplay(context.Background(), servers, flags.Args(), *acceptFile, *showExpected, stdout, stderr)
	if err == nil && count > 0 {
		return differencesCode
	}
	return exitCode(stderr, "replay", err)
}

func runReplay(ctx context.Context, servers replay.Servers, files []string, acceptFile string, showExpected bool, stdout, stderr io.Writer) (differences int, err error) {
	var accepted replay.Accepted
	if acceptFile != "" {
		if err := withFile(acceptFile, func(r io.Reader) (err error) {
			accepted, err = replay.ReadAccepted(acceptFile, r)
			return err
		}); err != nil {
			return 0, err
		}
	}
	var captured replay.Captured
	for _, file := range files {
		if err := withFile(file, func(r io.Reader) error { return captured.Read(file, r) }); err != nil {
			return 0, err
		}
	}
	if len(captured.Questions) == 0 {
		return 0, errors.New("the files have no question to ask")
	}
	questions := captured.ToAsk()
	least := time.Duration(len(questions)) * time.Second / time.Duration(servers.Rate)
	fmt.Fprintf(stderr, "asking %s and %s %d questions, which takes at least %s\n", servers.Old, servers.New, len(questions), least.Round(time.Second))
	report, err := replay.Run(ctx, servers, questions)
	if err != nil {
		return 0, err
	}
	text, differences := report.Format(&captured, accepted, showExpected)
	_, err = io.WriteString(stdout, text)
	return differences, err
}

func withFile(name string, use func(io.Reader) error) error {
	file, err := os.Open(name)
	if err != nil {
		return err
	}
	defer file.Close()
	return use(file)
}
