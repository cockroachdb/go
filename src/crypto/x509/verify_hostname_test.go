// Copyright 2025 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

package x509

import (
	"crypto/rand"
	"crypto/rsa"
	"encoding/pem"
	"log"
	"math/big"
	"net"
	"slices"
	"time"
)

func generatePEMCertWithRepeatSAN(currentTime int64, count int, san string) string {
	cert := Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Unix(currentTime, 0),
		NotAfter:     time.Unix(currentTime, 0),
	}
	if ip := net.ParseIP(san); ip != nil {
		cert.IPAddresses = slices.Repeat([]net.IP{ip}, count)
	} else {
		cert.DNSNames = slices.Repeat([]string{san}, count)
	}
	privKey, err := rsa.GenerateKey(rand.Reader, 4096)
	if err != nil {
		log.Fatal(err)
	}
	certBytes, err := CreateCertificate(rand.Reader, &cert, &cert, &privKey.PublicKey, privKey)
	if err != nil {
		log.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: certBytes,
	}))
}
