package main

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"

	"github.com/aws/aws-lambda-go/lambda"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

const (
	binaryPath  = "/tmp/server.test"
	testTimeout = "-test.timeout=50s"
	maxOutput   = 256 << 10
)

type runTestsRequest struct {
	Bucket string `json:"bucket"`
	Key    string `json:"key"`
}

func main() {
	lambda.Start(runTests)
}

func runTests(ctx context.Context, req runTestsRequest) (string, error) {
	if err := downloadBinary(ctx, req); err != nil {
		return "", err
	}
	out, err := exec.CommandContext(
		ctx, binaryPath, testTimeout).CombinedOutput()
	// Lambda rejects a response over 6 MB.
	if len(out) > maxOutput {
		out = out[len(out)-maxOutput:]
	}
	if err != nil {
		return "", fmt.Errorf("%s\n%w", out, err)
	}
	return string(out), nil
}

func downloadBinary(ctx context.Context, req runTestsRequest) error {
	cfg, err := awsconfig.LoadDefaultConfig(ctx)
	if err != nil {
		return fmt.Errorf("load aws config: %w", err)
	}
	obj, err := s3.NewFromConfig(cfg).GetObject(ctx, &s3.GetObjectInput{
		Bucket: &req.Bucket,
		Key:    &req.Key,
	})
	if err != nil {
		return fmt.Errorf("get s3://%s/%s: %w", req.Bucket, req.Key, err)
	}
	defer obj.Body.Close()

	body, err := gzip.NewReader(obj.Body)
	if err != nil {
		return fmt.Errorf("read the compressed test binary: %w", err)
	}
	file, err := os.OpenFile(
		binaryPath, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o755)
	if err != nil {
		return fmt.Errorf("create %s: %w", binaryPath, err)
	}
	if _, err := io.Copy(file, body); err != nil {
		file.Close()
		return fmt.Errorf("write %s: %w", binaryPath, err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close %s: %w", binaryPath, err)
	}
	return nil
}
