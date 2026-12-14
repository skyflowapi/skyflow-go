/*
	Copyright (c) 2022 Skyflow, Inc. 
*/
package util

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/joho/godotenv"

	sErrors "github.com/skyflowapi/skyflow-go/commonutils/errors"
)

func init() {
	err := godotenv.Load("../../.env")

	if err != nil {
		fmt.Println("Error loading .env file")
	}

}

func TestGetToken(t *testing.T) {
	_, err := GenerateToken("")
	var apiErr *sErrors.SkyflowError
	if !errors.As(err, &apiErr) {
		t.Fatalf("expect error to be Skyflow error, was not, %v", err)
	}
}

type generateBearerTokenTest struct {
	filePath string
	expected string
}

type generateBearerTokenFromCredsTest struct {
	creds    string
	expected string
}

type isValidTokenTest struct {
	token    string
	expected bool
}

func setUpGenerateBearerTokenTests() []generateBearerTokenTest {

	invalidJsonFilePath := "../../test/invalidJson.json"
	validFilePath := os.Getenv("CREDENTIALS_FILE_PATH")

	generateBearerTokenTests := []generateBearerTokenTest{
		{invalidJsonFilePath, "Provided json file is in wrong format"},
		{validFilePath, "Bearer"},
	}
	return generateBearerTokenTests
}

func setUpGenerateBearerTokenFromCredsTests() []generateBearerTokenFromCredsTest {

	pvtKey := generatePrivateKeyPEM()
	invalidKeyType := strings.Replace(pvtKey, "PRIVATE KEY", "PUBLIC KEY", 2)

	invalidPvtKeyCreds := credsJSON(map[string]string{"privateKey": "invalidKey"})
	invalidKeyTypeCreds := credsJSON(map[string]string{"privateKey": invalidKeyType})
	invalidClientIdCreds := credsJSON(map[string]string{"privateKey": pvtKey})
	invalidKeyIdCreds := credsJSON(map[string]string{"privateKey": pvtKey, "clientID": "cId"})
	invalidtokenURICreds := credsJSON(map[string]string{"privateKey": pvtKey, "clientID": "cId", "keyID": "kId"})
	invalidCreds := credsJSON(map[string]string{"privateKey": pvtKey, "clientID": "cId", "keyID": "kId", "tokenURI": "tokenURI"})
	invalidCreds2 := credsJSON(map[string]string{"privateKey": pvtKey, "clientID": "cId", "keyID": "kId", "tokenURI": "https://manage.skyflowapis.com/v1/auth/sa/oauth/token"})
	generateBearerTokenFromCredsTests := []generateBearerTokenFromCredsTest{
		{"", "credentials string is not a valid json string format"},
		{"{}", "Unable to read privateKey"},
		{invalidPvtKeyCreds, "Unable to decode the RSA private PEM"},
		{invalidKeyTypeCreds, "RSA private key is of the wrong type Pem Type"},
		{invalidClientIdCreds, "Unable to read clientID"},
		{invalidKeyIdCreds, "Unable to read keyID"},
		{invalidtokenURICreds, "Unable to read tokenURI"},
		{invalidCreds, "Internal server error"},
		{invalidCreds2, "Error Occured"},
	}

	return generateBearerTokenFromCredsTests
}

// generatePrivateKeyPEM returns a throwaway PKCS#8 RSA key. These cases only
// need a well-formed key, not one registered with Skyflow.
func generatePrivateKeyPEM() string {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		panic(err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		panic(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
}

// credsJSON marshals fields so that any value, including a multi-line
// private key, is escaped correctly.
func credsJSON(fields map[string]string) string {
	b, err := json.Marshal(fields)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func setUpIsValidTests() []isValidTokenTest {

	expiredToken := os.Getenv("EXPIRED_TOKEN")

	isValidTokenTests := []isValidTokenTest{
		{"", false},
		{"invalidToken", false},
		{expiredToken, false},
	}

	return isValidTokenTests
}

func TestGenerateBearerToken(t *testing.T) {

	generateBearerTokenFromCredsTests := setUpGenerateBearerTokenTests()

	for _, test := range generateBearerTokenFromCredsTests {
		resp, err := GenerateBearerToken(test.filePath)
		check(resp, err, test.expected, t)
	}
}

func TestGenerateBearerTokenFromCreds(t *testing.T) {

	generateBearerTokenFromCredsTests := setUpGenerateBearerTokenFromCredsTests()

	for _, test := range generateBearerTokenFromCredsTests {

		resp, err := GenerateBearerTokenFromCreds(test.creds)
		check(resp, err, test.expected, t)
	}
}

func TestIsValid(t *testing.T) {

	isValidTokenTests := setUpIsValidTests()

	for _, test := range isValidTokenTests {
		if output := IsValid(test.token); output != test.expected {
			t.Errorf("Output %t not equal to expected %t", output, test.expected)
		}
	}
}

func check(resp *ResponseToken, err *sErrors.SkyflowError, expected string, t *testing.T) {
	if resp != nil {
		if resp.TokenType != expected {
			t.Errorf("Output %s not equal to expected %s", resp.TokenType, expected)
		}
	} else if err != nil {
		if !strings.Contains(err.GetMessage(), expected) {
			t.Errorf("Output %s not equal to expected %s", err.GetMessage(), expected)
		}
	}
}
