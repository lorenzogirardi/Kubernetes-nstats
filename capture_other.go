//go:build !linux

package main

import "errors"

type capture struct{}

func openCapture(string) (*capture, error)     { return nil, errors.New("packet capture needs Linux") }
func (c *capture) read([]byte) ([]byte, error) { return nil, errors.New("unsupported") }
func (c *capture) close()                      {}
