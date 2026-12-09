package s3_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
)

type signerAtTime struct {
	*v4.Signer
	at time.Time
}

func (s signerAtTime) PresignHTTP(ctx context.Context, creds aws.Credentials, req *http.Request,
	hash, service, region string, _ time.Time, opts ...func(*v4.SignerOptions),
) (string, http.Header, error) {
	return s.Signer.PresignHTTP(ctx, creds, req, hash, service, region, s.at, opts...)
}

// A shared presigner must retain the fresh SDK client's exact signature and
// signed headers when calls use different keys and expirations concurrently.
func TestConcurrentPresignMatchesFreshClient(t *testing.T) {
	fake := newFakeS3(t)
	store := fake.store()
	client := awss3.New(awss3.Options{
		BaseEndpoint: aws.String(fake.server.URL),
		Credentials:  credentials.NewStaticCredentialsProvider("local-test", "local-test", ""),
		Region:       "us-east-1",
		UsePathStyle: true,
	})
	sum := sha256.Sum256([]byte("upload payload"))
	for i := range 16 {
		t.Run("", func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			key := "objects/" + t.Name() + " +é%25.webp"
			ttl := time.Duration(i+1) * time.Minute
			var signed string
			var headers map[string]string
			var err error
			if i%2 == 0 {
				signed, _, err = store.PresignGet(ctx, key, ttl)
			} else {
				signed, headers, err = store.PresignPut(ctx, key, 14, hex.EncodeToString(sum[:]), "image/webp", ttl)
			}
			if err != nil {
				t.Fatal(err)
			}
			u, err := url.Parse(signed)
			if err != nil {
				t.Fatal(err)
			}
			at, err := time.Parse("20060102T150405Z", u.Query().Get("X-Amz-Date"))
			if err != nil {
				t.Fatal(err)
			}
			reference := awss3.NewPresignClient(client, func(o *awss3.PresignOptions) {
				signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
				o.Presigner = signerAtTime{Signer: signer, at: at}
			})
			if i%2 == 0 {
				want, err := reference.PresignGetObject(ctx, &awss3.GetObjectInput{
					Bucket: aws.String(fakeBucket), Key: &key,
				}, awss3.WithPresignExpires(ttl))
				if err != nil {
					t.Fatal(err)
				}
				if signed != want.URL {
					t.Fatalf("GET signature for %q differs from fresh SDK client", key)
				}
				return
			}
			want, err := reference.PresignPutObject(ctx, &awss3.PutObjectInput{
				Bucket: aws.String(fakeBucket), Key: &key, ContentLength: aws.Int64(14),
				ContentType: aws.String("image/webp"), ChecksumSHA256: aws.String(base64.StdEncoding.EncodeToString(sum[:])),
			}, awss3.WithPresignExpires(ttl))
			if err != nil {
				t.Fatal(err)
			}
			wantHeaders := make(map[string]string)
			for name, values := range want.SignedHeader {
				if !strings.EqualFold(name, "host") && len(values) > 0 {
					wantHeaders[name] = values[0]
				}
			}
			if signed != want.URL || !maps.Equal(headers, wantHeaders) {
				t.Fatalf("PUT signature or signed headers for %q differ from fresh SDK client", key)
			}
		})
	}
}
