package main

import (
	qrcode "github.com/skip2/go-qrcode"
)

// makeTerminalQR renders the pairing link as a compact terminal QR code.
func makeTerminalQR(link string) (string, error) {
	code, err := qrcode.New(link, qrcode.Low)
	if err != nil {
		return "", err
	}
	return code.ToSmallString(false), nil
}
