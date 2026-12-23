package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"golang.org/x/term"

	"github.com/North-Lab/cadastre/internal/password"
)

func hashPasswordCommand(stdin io.Reader, stdout, stderr io.Writer) int {
	hash, err := hashPassword(stdin, stderr)
	if err != nil {
		fmt.Fprintf(stderr, "cadastre hash-password: %v\n", err)
		return 1
	}
	fmt.Fprintln(stdout, hash)
	return 0
}

func hashPassword(stdin io.Reader, prompt io.Writer) (string, error) {
	chosen, err := readPassword(stdin, prompt)
	if err != nil {
		return "", err
	}
	return password.Hash(chosen)
}

func readPassword(stdin io.Reader, prompt io.Writer) ([]byte, error) {
	if file, ok := stdin.(*os.File); ok && term.IsTerminal(int(file.Fd())) {
		return promptForPassword(int(file.Fd()), prompt)
	}
	input, err := io.ReadAll(stdin)
	if err != nil {
		return nil, err
	}
	input = bytes.TrimSuffix(bytes.TrimSuffix(input, []byte("\n")), []byte("\r"))
	if bytes.ContainsAny(input, "\r\n") {
		return nil, errors.New("the password must be a single line")
	}
	return input, nil
}

func promptForPassword(terminal int, prompt io.Writer) ([]byte, error) {
	var answers [2][]byte
	for i, question := range []string{"Password: ", "Again: "} {
		fmt.Fprint(prompt, question)
		answer, err := term.ReadPassword(terminal)
		fmt.Fprintln(prompt)
		if err != nil {
			return nil, err
		}
		answers[i] = answer
	}
	if !bytes.Equal(answers[0], answers[1]) {
		return nil, errors.New("the passwords differ")
	}
	return answers[0], nil
}
