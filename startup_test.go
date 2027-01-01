package main

import (
	"os"
	"strings"
	"testing"
)

func TestSteamKeyConfiguration(t *testing.T) {
	t.Chdir(t.TempDir())
	if err := os.Mkdir("secret", 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := readSteamApiKey(); err == nil {
		t.Fatal("missing Steam key accepted")
	}
	for _, input := range []string{" \t\r\n", " fixture\n"} {
		if err := os.WriteFile("secret/steam_api_key.txt", []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
		key, err := readSteamApiKey()
		if key != strings.TrimSpace(input) || (err != nil) != (key == "") {
			t.Fatal("unexpected Steam key validation")
		}
	}
}

func TestReplayStorageConfiguration(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("AWS_CONFIG_FILE", "missing")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "missing")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_DEFAULT_PROFILE", "")
	t.Setenv("AWS_DEFAULT_REGION", "")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_ACCESS_KEY_ID", "fixture")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fixture")
	t.Setenv("AWS_IGNORE_CONFIGURED_ENDPOINT_URLS", "false")
	client, bucket, endpoint := s3Client, s3ReplayBucket, s3Endpoint
	defer func() { s3Client, s3ReplayBucket, s3Endpoint = client, bucket, endpoint }()
	const valid = "https://storage.example.invalid/"
	for _, tc := range []struct{ name, base, service, bucket, region, want string }{
		{"missing endpoint", "", "", "replay", "auto", "AWS_ENDPOINT_URL"},
		{"missing host", "https:///", "", "replay", "auto", "origin"},
		{"bad URL", "https://%zz", "", "replay", "auto", "origin"},
		{"credentials", "https://private:secret@host.test", "", "replay", "auto", "origin"},
		{"bad scheme", "ftp://host.test", "", "replay", "auto", "origin"},
		{"missing bucket", valid, "", " ", "auto", "TAVERNKEEP_REPLAY_BUCKET"},
		{"missing region", valid, "", "replay", "", "AWS_REGION"},
		{"global", valid, "", "replay", "auto", ""},
		{"S3 override", "https://other.invalid", valid, "replay", "auto", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("AWS_REGION", tc.region)
			t.Setenv("AWS_ENDPOINT_URL", tc.base)
			t.Setenv("AWS_ENDPOINT_URL_S3", tc.service)
			t.Setenv("TAVERNKEEP_REPLAY_BUCKET", tc.bucket)
			err := initS3()
			if tc.want != "" {
				if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "secret") {
					t.Fatalf("expected safe configuration error mentioning %q, got %v", tc.want, err)
				}
				return
			}
			if err != nil || s3Client == nil || s3Endpoint != "replay.storage.example.invalid" || s3ReplayBucket != "replay" {
				t.Fatal(s3Endpoint, err)
			}
		})
	}
}
