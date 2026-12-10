// Command setup is the credentials wizard: it fills .env step by step (interactive), imports
// a KEY=VALUE file (-from), or checks that an instance is ready to run (-check).
//
//	go run ./cmd/setup                      # interactive, all steps
//	go run ./cmd/setup -only telegram,hirify
//	go run ./cmd/setup -from creds.env -rm  # batch import, then delete the file (-from - reads stdin)
//	go run ./cmd/setup -check               # readiness checklist, exit 1 if not ready
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	"golang.org/x/term"

	"jobpilot/internal/setup"
)

func main() {
	os.Exit(run())
}

func run() int {
	var (
		dir     = flag.String("dir", ".", "корень проекта (где .env, .env.example, config/, resources/)")
		envPath = flag.String("env", "", "путь к .env (по умолчанию <dir>/.env)")
		from    = flag.String("from", "", "пакетный режим: файл KEY=VALUE или «-» для stdin")
		check   = flag.Bool("check", false, "только проверить .env и файлы, ничего не менять (exit 1, если не готово)")
		only    = flag.String("only", "", "только эти шаги мастера через запятую: "+strings.Join(setup.Steps, ","))
		noVer   = flag.Bool("no-verify", false, "не проверять ключи по сети (и не выбирать ленту Hirify)")
		rmFrom  = flag.Bool("rm", false, "с -from файл: удалить файл с ключами после импорта (ключи уже в .env)")
		tgWait  = flag.Duration("tg-wait", 3*time.Minute, "сколько ждать /start от бота")
	)
	flag.Usage = func() {
		fmt.Fprintf(flag.CommandLine.Output(), "jobpilot setup — настройка ключей в .env\n\n"+
			"  go run ./cmd/setup                 мастер: ключи по одному, с проверкой\n"+
			"  go run ./cmd/setup -from creds.env пачкой из файла KEY=VALUE (-from - = вставить в stdin)\n"+
			"  go run ./cmd/setup -check          чек-лист готовности\n\nФлаги:\n")
		flag.PrintDefaults()
	}
	flag.Parse()

	var steps []string
	for _, s := range strings.Split(*only, ",") {
		if s = strings.TrimSpace(strings.ToLower(s)); s == "" {
			continue
		}
		if !contains(setup.Steps, s) {
			fmt.Fprintf(os.Stderr, "неизвестный шаг %q, есть: %s\n", s, strings.Join(setup.Steps, ","))
			return 2
		}
		steps = append(steps, s)
	}

	// Ctrl+C keeps its default meaning (exit; progress is saved after every step), except while
	// waiting for /start, where it only stops the wait and the wizard asks for the chat id.
	ctx := context.Background()
	opt := setup.Options{
		Dir:          *dir,
		EnvPath:      *envPath,
		API:          &setup.HTTPAPI{},
		TelegramWait: *tgWait,
		NoVerify:     *noVer,
		Interruptible: func(parent context.Context) (context.Context, context.CancelFunc) {
			return signal.NotifyContext(parent, os.Interrupt)
		},
	}
	stdinTTY := term.IsTerminal(int(os.Stdin.Fd()))
	if stdinTTY {
		opt.ReadSecret = readSecret
	}

	switch {
	case *check:
		opt.In = strings.NewReader("")
		s, err := setup.Open(opt)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if !s.Check(ctx) {
			return 1
		}
		return 0

	case *from != "":
		var r io.Reader
		source := *from
		if *from == "-" {
			source = "stdin"
			// Always shown: under `docker run -i` stdin is a pipe, yet a person is typing.
			fmt.Fprintln(os.Stderr, "Вставьте строки KEY=VALUE и нажмите Ctrl+D (в новой строке):")
			r = os.Stdin
		} else {
			f, err := os.Open(*from)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			defer f.Close()
			r = f
		}
		opt.In = strings.NewReader("")
		s, err := setup.Open(opt)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		ok, err := s.Batch(ctx, r, source)
		if err != nil {
			fmt.Fprintln(os.Stderr, "❌", err)
			return 1
		}
		if source != "stdin" {
			// The keys are in .env now; the source file is only a leak waiting to happen.
			if *rmFrom {
				if err := os.Remove(*from); err != nil {
					fmt.Fprintf(os.Stderr, "⚠️  не смог удалить %s: %v — удалите вручную: rm %s\n", *from, err, *from)
				} else {
					fmt.Printf("\n🗑  Файл %s удалён: ключи уже сохранены в .env.\n", *from)
				}
			} else {
				fmt.Printf("\nФайл %s больше не нужен — удалите его, в нём секреты: rm %s\n", *from, *from)
			}
		}
		if !ok {
			return 1
		}
		return 0
	}

	if !stdinTTY {
		fmt.Fprintln(os.Stderr, "stdin не терминал: секреты будут видны при вводе. Для автоматизации используй -from.")
	}
	s, err := setup.Open(opt)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if err := s.Run(ctx, steps); err != nil {
		fmt.Fprintln(os.Stderr, "\n❌", err)
		return 1
	}
	return 0
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// readSecret reads a line without echo. Ctrl+C during the read restores the terminal
// (echo back on) before exiting.
func readSecret() (string, error) {
	fd := int(os.Stdin.Fd())
	state, err := term.GetState(fd)
	if err != nil {
		return "", err
	}
	sig := make(chan os.Signal, 1)
	done := make(chan struct{})
	signal.Notify(sig, os.Interrupt)
	go func() {
		select {
		case <-sig:
			_ = term.Restore(fd, state)
			fmt.Fprintln(os.Stderr, "\nПрервано. Всё, что уже введено, сохранено.")
			os.Exit(130)
		case <-done:
		}
	}()
	defer func() {
		signal.Stop(sig)
		close(done)
	}()
	b, err := term.ReadPassword(fd)
	return string(b), err
}
