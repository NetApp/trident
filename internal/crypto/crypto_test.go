// Copyright 2024 NetApp, Inc. All Rights Reserved.

package crypto

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenerateAESKey(t *testing.T) {
	var (
		key1, key2 string
		err        error
	)

	// Test key creation
	if key1, err = GenerateAESKey(); err != nil {
		t.Fatalf("AES key generation failed; %v", err)
	}

	// Test key encoding
	keyBytes, err2 := base64.StdEncoding.DecodeString(key1)
	if err2 != nil {
		t.Fatal("AES key is not a base64-encoded string")
	}

	// Test key length
	if len(keyBytes) != 32 {
		t.Error("AES key is not 32 bytes long.")
	}

	// Test key uniqueness
	if key2, err = GenerateAESKey(); err != nil {
		t.Fatalf("AES key generation failed; %v", err)
	}
	if key1 == key2 {
		t.Error("AES keys are not random.")
	}
}

func TestEncryptStringWithAES(t *testing.T) {
	var (
		encodedKey, encryptedText, decryptedText string
		key, encryptedBytes                      []byte
		err                                      error
	)

	random512bytes := make([]byte, 512) // Max CHAP secret length
	_, err = rand.Read(random512bytes)
	if err != nil {
		t.Fatalf("could not generate 512 byte string; %v", err)
	}
	plainTexts := []string{
		"Foobar",
		"",
		" ",
		"1234",
		"ಠ_ಠ",
		"!@#$%^&*?",
		"Lorem ipsum dolor sit amet, consectetur adipiscing elit, " +
			"sed do eiusmod tempor incididunt ut labore et dolore magna aliqua. Ut enim ad minim veniam, " +
			"quis nostrud exercitation ullamco laboris nisi ut aliquip ex ea commodo consequat. " +
			"Duis aute irure dolor in reprehenderit in voluptate velit esse cillum dolore eu fugiat nulla pariatur. " +
			"Excepteur sint occaecat cupidatat non proident, " +
			"sunt in culpa qui officia deserunt mollit anim id est laborum.",
		string(random512bytes),
	}

	if encodedKey, err = GenerateAESKey(); err != nil {
		t.Fatalf("AES key generation failed; %v", err)
	}
	if key, err = base64.StdEncoding.DecodeString(encodedKey); err != nil {
		t.Fatalf("Could not decode AES key; %v", err)
	}

	for _, plainText := range plainTexts {
		// Test string encryption
		if encryptedText, err = EncryptStringWithAES(plainText, key); err != nil {
			t.Fatalf("Encryption of text failed; %v", err)
		}

		// Test that the string was modified
		if encryptedText == plainText {
			t.Fatal("The string was not modified.")
		}

		// Test that the result is base64-encoded
		if encryptedBytes, err = base64.StdEncoding.DecodeString(encryptedText); err != nil {
			t.Error("Returned string is not base64-encoded.")
		}

		// Test that the result is encrypted
		if bytes.Equal([]byte(plainText), encryptedBytes) {
			t.Fatal("The string was not encrypted.")
		}

		// Test decryption
		if decryptedText, err = DecryptStringWithAES(encryptedText, key); err != nil {
			t.Fatalf("String could not be decrypted back; %v", err)
		}

		// Test the decrypted result matches the original string
		if plainText != decryptedText {
			t.Error("Decrypted string does not match original string.")
		}
	}
}

func TestPKCS7Pad(t *testing.T) {
	blockSize := 16 // aes block size is 16
	inputSizes := []int{
		0,
		1,
		blockSize,
		123,
		512,
	}
	for _, inputSize := range inputSizes {
		input := make([]byte, inputSize)
		paddedInput := PKCS7Pad(input, blockSize)

		// Test that padding was added, no matter the input size
		if len(paddedInput) <= inputSize {
			t.Errorf("padding was not added when input was %d bytes long", inputSize)
		}
		// Test that padded result is a multiple of block size
		if len(paddedInput)%blockSize != 0 {
			t.Error("padding was not added to a multiple of block size")
		}
		// Test that there is a proper amount of padding
		padLength := int(paddedInput[len(paddedInput)-1])
		if padLength <= 0 || padLength > blockSize {
			t.Error("padding must be at least 1 byte and no more than the block size")
		}
		// Test that the value of the pad bytes is correct
		if len(paddedInput)-padLength != inputSize {
			t.Error("padded values are incorrect")
		}
		// Test that we can unpad
		output, err := PKCS7Unpad(paddedInput)
		if err != nil {
			t.Error(err.Error())
		}
		if !bytes.Equal(output, input) {
			t.Error("padding was properly removed")
		}
	}
}

func TestBigIntHash(t *testing.T) {
	var n big.Int
	h, err := bigIntHash(&n)
	if err != nil {
		t.Error(err.Error())
	}

	if bytes.Compare(h, n.Bytes()) == 0 {
		t.Error("bigIntHash returned big int unchanged")
	}

	n.SetInt64(1)
	h1, err := bigIntHash(&n)
	if err != nil {
		t.Error(err.Error())
	}

	if bytes.Compare(h, h1) == 0 {
		t.Error("bigIntHash returned same result for different inputs")
	}
}

func TestGenerateRandomPassword(t *testing.T) {
	tests := []struct {
		name        string
		length      int
		lowerChar   bool
		upperChar   bool
		digitChar   bool
		specialChar bool
		expectError bool
	}{
		{
			name:        "all character sets",
			length:      12,
			lowerChar:   true,
			upperChar:   true,
			digitChar:   true,
			specialChar: true,
			expectError: false,
		},
		{
			name:        "lowerChar and digit",
			length:      8,
			lowerChar:   true,
			upperChar:   false,
			digitChar:   true,
			specialChar: false,
			expectError: false,
		},
		{
			name:        "uppercase and digit",
			length:      8,
			lowerChar:   false,
			upperChar:   true,
			digitChar:   true,
			specialChar: false,
			expectError: false,
		},
		{
			name:        "lowerchar, upperChar and digit",
			length:      8,
			lowerChar:   true,
			upperChar:   true,
			digitChar:   true,
			specialChar: false,
			expectError: false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := context.Background()
			password := GenerateRandomPassword(ctx, test.length, test.lowerChar, test.upperChar, test.digitChar,
				test.specialChar)
			if test.expectError {
				assert.Empty(t, password)
			} else {
				assert.NotEmpty(t, password)
				assert.Equal(t, test.length, len(password))
				if test.lowerChar || test.upperChar {
					assert.Regexp(t, `[a-zA-Z]`, password)
				}
				if test.digitChar {
					assert.Regexp(t, `[0-9]`, password)
				}
			}
		})
	}
}

// TestGenerateRandomPassword_DefaultCharsetAndRandFailure pins that a password with no character set selected is
// drawn from letters and digits only, and that a failing random source yields an empty password, never a
// predictable one.
func TestGenerateRandomPassword_DefaultCharsetAndRandFailure(t *testing.T) {
	const length = 16

	tests := []struct {
		name     string
		randOK   int
		failRand bool
		want     *regexp.Regexp
	}{
		{
			name: "no character set uses letters and digits",
			want: regexp.MustCompile(`^[A-Za-z0-9]{16}$`),
		},
		{
			name:     "random source fails on the first character",
			failRand: true,
			want:     regexp.MustCompile(`^$`),
		},
		{
			name:     "random source fails mid-password",
			randOK:   5,
			failRand: true,
			want:     regexp.MustCompile(`^$`),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if tc.failRand {
				failRandAfter(t, tc.randOK)
			}

			password := GenerateRandomPassword(context.Background(), length, false, false, false, false)
			assert.Regexp(t, tc.want, password, "the password must match the expected charset and length")
			if !tc.failRand {
				assert.Regexp(t, `[A-Za-z]`, password, "a default password must contain a letter")
				assert.Regexp(t, `[0-9]`, password, "a default password must contain a digit")
			}
		})
	}
}

// SUSPECTED BUG: GenerateRandomPassword loops forever when the chosen character sets or the length can never yield both
//   a letter and a digit (lowercase only, digits only, specials only, or length 0 or 1).
// Expected: a password of the requested length for every flag combination the signature accepts, requiring a letter and
//   a digit only when both are possible, or an empty password like its other failure paths.
// Today: the retry loop never exits, so the call spins one CPU forever and never returns.
// Uncomment this test when the fix merges; it fails on the current code and must pass with the fix.
//
// func TestGenerateRandomPassword_SuspectedBug_ReturnsForEveryCharsetChoice(t *testing.T) {
// 	tests := []struct {
// 		name                          string
// 		length                        int
// 		lower, upper, digit, specials bool
// 	}{
// 		{name: "lowercase only", length: 10, lower: true},
// 		{name: "digits only", length: 10, digit: true},
// 		{name: "special characters only", length: 10, specials: true},
// 		{name: "one character from every set", length: 1, lower: true, upper: true, digit: true, specials: true},
// 	}
//
// 	for _, tc := range tests {
// 		t.Run(tc.name, func(t *testing.T) {
// 			done := make(chan string, 1)
// 			go func() {
// 				done <- GenerateRandomPassword(context.Background(), tc.length, tc.lower, tc.upper, tc.digit,
// 					tc.specials)
// 			}()
//
// 			select {
// 			case password := <-done:
// 				assert.Len(t, password, tc.length, "the password must have the requested length")
// 			case <-time.After(5 * time.Second):
// 				assert.Fail(t, "GenerateRandomPassword must return for every character set choice")
// 			}
// 		})
// 	}
// }

type failingReader struct{}

func (f failingReader) Read([]byte) (int, error) {
	return 0, errors.New("simulated crypto/rand failure")
}

// errSimulatedRand is returned by countdownReader once its successful reads are used up.
var errSimulatedRand = errors.New("simulated crypto/rand failure")

// countdownReader delegates the first ok reads to next, then fails; with once set only that one read fails and
// later reads are delegated again.
type countdownReader struct {
	ok     int
	once   bool
	failed bool
	next   io.Reader
}

func (c *countdownReader) Read(b []byte) (int, error) {
	if c.ok > 0 {
		c.ok--
		return c.next.Read(b)
	}
	if c.once && c.failed {
		return c.next.Read(b)
	}
	c.failed = true
	return 0, errSimulatedRand
}

// failRandAfter makes crypto/rand.Reader fail every read after ok successful reads and restores it when the test
// ends.
func failRandAfter(t *testing.T, ok int) {
	t.Helper()
	setRandReader(t, &countdownReader{ok: ok, next: rand.Reader})
}

// failRandOnceAfter makes only the read after ok successful reads of crypto/rand.Reader fail and restores the
// reader when the test ends.
func failRandOnceAfter(t *testing.T, ok int) {
	t.Helper()
	setRandReader(t, &countdownReader{ok: ok, once: true, next: rand.Reader})
}

// setRandReader replaces crypto/rand.Reader and restores the previous reader when the test ends.
func setRandReader(t *testing.T, r io.Reader) {
	t.Helper()
	prev := rand.Reader
	t.Cleanup(func() { rand.Reader = prev })
	rand.Reader = r
}

func TestRandomLowerAlphaNumericString_Format(t *testing.T) {
	s := RandomLowerAlphaNumericString(6)
	pattern := regexp.MustCompile(`^[a-z0-9]{6}$`)
	assert.Regexp(t, pattern, s)
}

func TestRandomLowerAlphaNumericString_Length(t *testing.T) {
	for _, n := range []int{1, 3, 6, 10} {
		assert.Equal(t, n, len(RandomLowerAlphaNumericString(n)))
	}
}

func TestRandomLowerAlphaNumericString_ConcurrentUniqueness(t *testing.T) {
	const goroutines = 100
	results := make([]string, goroutines)
	var wg sync.WaitGroup

	wg.Add(goroutines)
	for i := 0; i < goroutines; i++ {
		go func(idx int) {
			defer wg.Done()
			results[idx] = RandomLowerAlphaNumericString(6)
		}(i)
	}
	wg.Wait()

	seen := make(map[string]bool, goroutines)
	for _, s := range results {
		assert.False(t, seen[s], "duplicate string generated: %s", s)
		seen[s] = true
	}
}

func TestRandomLowerAlphaNumericString_FallbackOnRandFailure(t *testing.T) {
	original := randReader
	randReader = failingReader{}
	defer func() { randReader = original }()

	s := RandomLowerAlphaNumericString(6)

	pattern := regexp.MustCompile(`^[a-z0-9]{6}$`)
	assert.Regexp(t, pattern, s)
	assert.Equal(t, 6, len(s))
}

func TestRandomLowerAlphaNumericString_FallbackProducesDifferentValues(t *testing.T) {
	original := randReader
	randReader = failingReader{}
	defer func() { randReader = original }()

	seen := make(map[string]bool)
	for i := 0; i < 100; i++ {
		seen[RandomLowerAlphaNumericString(6)] = true
	}
	assert.Greater(t, len(seen), 1, "fallback should produce varying values")
}

func TestRandomLowerAlphaNumericString_DefaultReader(t *testing.T) {
	assert.Equal(t, rand.Reader, randReader)
}

// decodeCertInfoPEM base64-decodes a CertInfo field and returns its single PEM block.
func decodeCertInfoPEM(t *testing.T, encoded string) *pem.Block {
	t.Helper()
	pemBytes, err := base64.StdEncoding.DecodeString(encoded)
	require.NoError(t, err, "every CertInfo field must be base64-encoded PEM")
	block, rest := pem.Decode(pemBytes)
	require.NotNil(t, block, "every CertInfo field must contain a PEM block")
	require.Empty(t, rest, "every CertInfo field must contain exactly one PEM block")
	return block
}

// TestMakeHTTPCertInfo pins that MakeHTTPCertInfo returns EC keys and a CA that signs a server cert for the
// server name and a client cert for the client name.
func TestMakeHTTPCertInfo(t *testing.T) {
	certInfo, err := MakeHTTPCertInfo("trident-ca", "trident-csi", "trident-node")
	require.NoError(t, err, "generating the HTTP cert info must succeed")
	require.NotNil(t, certInfo, "a successful generation must return cert info")

	for _, key := range []string{certInfo.CAKey, certInfo.ServerKey, certInfo.ClientKey} {
		block := decodeCertInfoPEM(t, key)
		assert.Equal(t, "EC PRIVATE KEY", block.Type, "every private key must be PEM-typed as an EC private key")
		_, err := x509.ParseECPrivateKey(block.Bytes)
		assert.NoError(t, err, "every private key must parse as an EC private key")
	}

	parseCert := func(encoded string) *x509.Certificate {
		block := decodeCertInfoPEM(t, encoded)
		require.Equal(t, "CERTIFICATE", block.Type, "every certificate must be PEM-typed as a certificate")
		cert, err := x509.ParseCertificate(block.Bytes)
		require.NoError(t, err, "every certificate must parse as X.509")
		return cert
	}
	caCert := parseCert(certInfo.CACert)
	serverCert := parseCert(certInfo.ServerCert)
	clientCert := parseCert(certInfo.ClientCert)

	assert.True(t, caCert.IsCA, "the CA certificate must be marked as a CA")
	assert.Equal(t, "trident-ca", caCert.Subject.CommonName, "the CA common name must be the requested CA name")
	assert.Equal(t, []string{"NetApp"}, caCert.Subject.Organization, "the CA organization must be NetApp")
	assert.Equal(t, "trident-csi", serverCert.Subject.CommonName,
		"the server common name must be the requested server name")
	assert.Equal(t, []string{"trident-csi"}, serverCert.DNSNames, "the server cert must be valid for the server name")
	assert.Equal(t, "trident-node", clientCert.Subject.CommonName,
		"the client common name must be the requested client name")

	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	_, err = serverCert.Verify(x509.VerifyOptions{
		Roots:       roots,
		DNSName:     "trident-csi",
		KeyUsages:   []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		CurrentTime: time.Now(),
	})
	assert.NoError(t, err, "the server cert must chain to the CA for server auth on the server name")
	_, err = clientCert.Verify(x509.VerifyOptions{
		Roots:     roots,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	})
	assert.NoError(t, err, "the client cert must chain to the CA for client auth")

	pairs := []struct{ name, cert, key string }{
		{name: "CA", cert: certInfo.CACert, key: certInfo.CAKey},
		{name: "server", cert: certInfo.ServerCert, key: certInfo.ServerKey},
		{name: "client", cert: certInfo.ClientCert, key: certInfo.ClientKey},
	}
	for _, pair := range pairs {
		certPEM := pem.EncodeToMemory(decodeCertInfoPEM(t, pair.cert))
		keyPEM := pem.EncodeToMemory(decodeCertInfoPEM(t, pair.key))
		_, err := tls.X509KeyPair(certPEM, keyPEM)
		assert.NoError(t, err, "the %s certificate must carry the public key of the %s private key", pair.name,
			pair.name)
	}
}

// TestMakeHTTPCertInfo_SerialFailure pins that a failure to draw any certificate serial number fails the whole
// generation with that error and returns no partial cert info, so no key material leaks out of a failed call.
func TestMakeHTTPCertInfo_SerialFailure(t *testing.T) {
	tests := []struct {
		name   string
		randOK int
	}{
		{name: "CA serial", randOK: 0},
		{name: "server serial", randOK: 1},
		{name: "client serial", randOK: 2},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			failRandOnceAfter(t, tc.randOK)

			certInfo, err := MakeHTTPCertInfo("trident-ca", "trident-csi", "trident-node")
			assert.ErrorIs(t, err, errSimulatedRand, "the serial number failure must be returned")
			assert.Nil(t, certInfo, "a failed generation must not return partial keys or certificates")
		})
	}
}

// TestKeyToBase64String_UnknownCurve pins that a key on a curve x509 cannot encode is rejected with an error and
// no encoded key.
func TestKeyToBase64String_UnknownCurve(t *testing.T) {
	key := &ecdsa.PrivateKey{
		PublicKey: ecdsa.PublicKey{Curve: &elliptic.CurveParams{Name: "unnamed", BitSize: 8}},
		D:         big.NewInt(7),
	}

	encoded, err := keyToBase64String(key)
	assert.ErrorContains(t, err, "unknown elliptic curve", "a key on an unnamed curve must not be marshalled")
	assert.Empty(t, encoded, "a key that cannot be marshalled must not be encoded")
}

// TestEncryptStringWithAES_InvalidKey pins that EncryptStringWithAES rejects a key that is not a valid AES key size
// and returns no ciphertext. TestEncryptStringWithAES is a round trip over plaintexts with one valid key, so these
// key-size rows do not fit it.
func TestEncryptStringWithAES_InvalidKey(t *testing.T) {
	tests := []struct {
		name string
		key  []byte
	}{
		{name: "empty", key: nil},
		{name: "five bytes", key: []byte("short")},
		{name: "one byte over AES-128", key: make([]byte, 17)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			encrypted, err := EncryptStringWithAES("secret", tc.key)

			var keySizeErr aes.KeySizeError
			require.ErrorAs(t, err, &keySizeErr, "a %d-byte key must be rejected as an invalid AES key size",
				len(tc.key))
			assert.Equal(t, aes.KeySizeError(len(tc.key)), keySizeErr, "the error must report the rejected key size")
			assert.Empty(t, encrypted, "a rejected key must not produce ciphertext")
		})
	}
}

// TestEncryptStringWithAES_RandFailure pins that EncryptStringWithAES fails with the random-source error when no IV
// can be drawn, and returns neither ciphertext nor the plaintext or key in the error.
func TestEncryptStringWithAES_RandFailure(t *testing.T) {
	const plainText = "chap-initiator-secret"
	key := bytes.Repeat([]byte{0x5a}, 32)
	failRandAfter(t, 0)

	encrypted, err := EncryptStringWithAES(plainText, key)
	require.ErrorIs(t, err, errSimulatedRand, "a failure to draw the IV must be returned")
	assert.Empty(t, encrypted, "no ciphertext may be returned without a random IV")
	assert.NotContains(t, err.Error(), plainText, "the error must not reveal the plaintext secret")
	assert.NotContains(t, err.Error(), string(key), "the error must not reveal the key")
}

// TestDecryptStringWithAES_Errors pins that DecryptStringWithAES rejects bad base64, a ciphertext shorter than one
// AES block, an invalid key and a payload whose padding length exceeds its size.
func TestDecryptStringWithAES_Errors(t *testing.T) {
	key := make([]byte, 32)

	tests := []struct {
		name          string
		encryptedText string
		key           []byte
		assertErr     assert.ErrorAssertionFunc
	}{
		{
			name:          "invalid base64",
			encryptedText: "not base64!!",
			key:           key,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				var b64Err base64.CorruptInputError
				return assert.ErrorAs(t, err, &b64Err, "non-base64 input must fail base64 decoding")
			},
		},
		{
			name:          "shorter than one block",
			encryptedText: base64.StdEncoding.EncodeToString([]byte("short")),
			key:           key,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "encrypted text too short",
					"a ciphertext without a full IV must be rejected as too short")
			},
		},
		{
			name:          "invalid key",
			encryptedText: base64.StdEncoding.EncodeToString(make([]byte, 32)),
			key:           []byte("short"),
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				var keySizeErr aes.KeySizeError
				return assert.ErrorAs(t, err, &keySizeErr, "a 5-byte key must be rejected as an invalid AES key size")
			},
		},
		{
			name:          "invalid padding",
			encryptedText: base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xff}, 17)),
			key:           key,
			assertErr: func(t assert.TestingT, err error, _ ...interface{}) bool {
				return assert.ErrorContains(t, err, "error unpadding",
					"a padding length larger than the payload must be rejected")
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			plainText, err := DecryptStringWithAES(tc.encryptedText, tc.key)
			tc.assertErr(t, err)
			assert.Empty(t, plainText, "a failed decryption must not return plaintext")
		})
	}
}

// TestPKCS7Unpad_InvalidPadding pins that PKCS7Unpad rejects a padding length larger than the input.
func TestPKCS7Unpad_InvalidPadding(t *testing.T) {
	out, err := PKCS7Unpad([]byte{1, 2, 3, 200})
	assert.ErrorContains(t, err, "error unpadding", "a padding length of 200 on 4 bytes must be rejected")
	assert.Nil(t, out, "a rejected unpad must not return data")
}

// SUSPECTED BUG: DecryptStringWithAES panics on a ciphertext of exactly one AES block (IV only): PKCS7Unpad indexes
//   input[-1] on the empty payload.
// Expected: an error, like the too-short check just above it, which rejects anything under aes.BlockSize; its callers
//   in frontend/csi/utils.go and core/node/graft.go decrypt CHAP secrets and handle errors, not panics.
// Today: an index out of range [-1] panic.
// Uncomment this test when the fix merges; it fails on the current code and must pass with the fix.
//
// func TestDecryptStringWithAES_SuspectedBug_IVOnlyInputIsAnError(t *testing.T) {
// 	key := make([]byte, 32)
// 	ivOnly := base64.StdEncoding.EncodeToString(make([]byte, aes.BlockSize))
//
// 	var plainText string
// 	var err error
// 	require.NotPanics(t, func() { plainText, err = DecryptStringWithAES(ivOnly, key) },
// 		"an IV without an encrypted block must not panic")
// 	assert.Error(t, err, "an IV without an encrypted block must be rejected")
// 	assert.Empty(t, plainText, "a rejected ciphertext must not return plaintext")
// }

// TestPKCS7Pad_BlockSizeLimit pins that PKCS7Pad accepts a pad length of up to 255 bytes and panics, rather than
// writing a truncated pad byte, when the pad length does not fit in one byte.
func TestPKCS7Pad_BlockSizeLimit(t *testing.T) {
	tests := []struct {
		name      string
		inputLen  int
		blockSize int
		wantPanic bool
	}{
		{name: "pad of 255 fits in a byte", inputLen: 0, blockSize: 255},
		{name: "pad of 200 under a large block", inputLen: 100, blockSize: 300},
		{name: "pad of 256 overflows a byte", inputLen: 0, blockSize: 256, wantPanic: true},
		{name: "pad of 300 overflows a byte", inputLen: 300, blockSize: 300, wantPanic: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			input := make([]byte, tc.inputLen)
			if tc.wantPanic {
				assert.Panics(t, func() { PKCS7Pad(input, tc.blockSize) }, "a pad length above 255 must panic")
				return
			}

			padded := PKCS7Pad(input, tc.blockSize)
			assert.Len(t, padded, tc.blockSize, "the input must be padded to one full block")
			unpadded, err := PKCS7Unpad(padded)
			require.NoError(t, err, "a padded block must unpad")
			assert.Len(t, unpadded, tc.inputLen, "unpadding must restore the input length")
		})
	}
}

// TestRandomNumber pins that RandomNumber always returns a value in [0, max) and, when max allows it, varies
// between draws. With 200 draws the chance of a correct generator producing a single value for max 10 is 10^-199.
func TestRandomNumber(t *testing.T) {
	const draws = 200

	tests := []struct {
		name         string
		max          int
		wantDistinct int
	}{
		{name: "one", max: 1, wantDistinct: 1},
		{name: "small", max: 10, wantDistinct: 2},
		{name: "large", max: 1 << 30, wantDistinct: 2},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			seen := make(map[int]struct{}, draws)
			for i := 0; i < draws; i++ {
				n := RandomNumber(tc.max)
				assert.GreaterOrEqual(t, n, 0, "a random number must not be negative")
				assert.Less(t, n, tc.max, "a random number must be below max")
				seen[n] = struct{}{}
			}
			assert.GreaterOrEqual(t, len(seen), tc.wantDistinct,
				"random numbers must vary between draws whenever max allows more than one value")
		})
	}
}

// TestRandomNumber_FallbackOnRandFailure pins that RandomNumber still returns values in [0, max), and varying
// ones, from the math/rand fallback when crypto/rand fails.
func TestRandomNumber_FallbackOnRandFailure(t *testing.T) {
	const draws = 200
	failRandAfter(t, 0)

	seen := make(map[int]struct{}, draws)
	for i := 0; i < draws; i++ {
		n := RandomNumber(10)
		assert.GreaterOrEqual(t, n, 0, "a fallback random number must not be negative")
		assert.Less(t, n, 10, "a fallback random number must be below max")
		seen[n] = struct{}{}
	}
	assert.GreaterOrEqual(t, len(seen), 2, "fallback random numbers must vary between draws")
	assert.Zero(t, RandomNumber(1), "the only value below a max of 1 is 0")
}

// TestRandomString pins that RandomString returns exactly size upper-case ASCII letters.
func TestRandomString(t *testing.T) {
	tests := []struct {
		name string
		size int
	}{
		{name: "empty", size: 0},
		{name: "short", size: 8},
		{name: "long", size: 256},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s := RandomString(tc.size)
			assert.Len(t, s, tc.size, "a random string must have the requested length")
			assert.Regexp(t, regexp.MustCompile(`^[A-Z]*$`), s, "a random string must contain only A-Z")
		})
	}
}
