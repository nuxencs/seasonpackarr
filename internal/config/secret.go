// Copyright (c) 2026, nuxen and the seasonpackarr contributors.
// SPDX-License-Identifier: GPL-2.0-or-later

package config

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
)

const (
	fileEnvSuffix = "_FILE"
	// maxSecretFileSize caps reads from a secret file so a misconfigured path (such as a media file) cannot exhaust memory.
	maxSecretFileSize = 64 * 1024
)

var (
	errSecretFileIsDir      = errors.New("points to a directory, not a file")
	errSecretFileNotRegular = errors.New("does not point to a regular file")
)

func checkSecretFileInfo(info fs.FileInfo) error {
	if info.IsDir() {
		return errSecretFileIsDir
	}
	if !info.Mode().IsRegular() {
		return errSecretFileNotRegular
	}
	return nil
}

// readSecretFile reads the secret value from path and trims trailing CR/LF line endings.
// Errors omit both the file path and the file contents, because a misconfigured variable or the file itself can hold a secret.
func readSecretFile(path string) (string, error) {
	if _, err := parseString(path); err != nil {
		return "", err
	}
	if strings.TrimSpace(path) == "" {
		return "", errors.New("has no file path; set a file path or remove the variable")
	}

	f, err := openSecretFile(path)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()

	info, err := f.Stat()
	if err != nil {
		return "", fmt.Errorf("could not be read: %w", unwrapPathError(err))
	}
	if err := checkSecretFileInfo(info); err != nil {
		return "", err
	}

	data, err := io.ReadAll(io.LimitReader(f, maxSecretFileSize+1))
	if err != nil {
		return "", fmt.Errorf("could not be read: %w", unwrapPathError(err))
	}
	if len(data) > maxSecretFileSize {
		return "", fmt.Errorf("exceeds the maximum secret file size of %d bytes", maxSecretFileSize)
	}

	value := strings.TrimRight(string(data), "\r\n")
	if value == "" {
		return "", errors.New("points to an empty file")
	}
	return value, nil
}

// unwrapPathError strips the path from an *fs.PathError so a secret passed by mistake in a *_FILE variable is never echoed.
func unwrapPathError(err error) error {
	if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
		return pathErr.Err
	}
	return err
}

// LookupSecret reads a CLI secret from environ, checking both name and name+"_FILE".
// Empty values are treated as unset. Setting both non-empty returns an error.
func LookupSecret(environ []string, name string) (string, error) {
	return newEnvironment(environ).lookupSecret(name)
}

func (e environment) lookupSecret(name string) (string, error) {
	directVar, directVal, _ := e.lookupVariable(name)
	fileVar, fileVal, _ := e.lookupVariable(name + fileEnvSuffix)

	if directVal != "" && fileVal != "" {
		return "", fmt.Errorf("environment variables %s and %s cannot both be set", directVar.name, fileVar.name)
	}
	if fileVal != "" {
		secret, err := readSecretFile(fileVal)
		if err != nil {
			return "", fmt.Errorf("environment variable %s %w", fileVar.name, err)
		}
		secret, err = parseString(secret)
		if err != nil {
			return "", fmt.Errorf("environment variable %s %w", fileVar.name, err)
		}
		return secret, nil
	}
	if directVal != "" {
		secret, err := parseString(directVal)
		if err != nil {
			return "", fmt.Errorf("environment variable %s %w", directVar.name, err)
		}
		return secret, nil
	}
	return "", nil
}
