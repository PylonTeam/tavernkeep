package main

import (
	"context"
	"io"
	"log"
	"mime/multipart"
	"net/url"
	"os"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

var replayUploads sync.Map // match ID -> completion channel
var replaySlots = make(chan struct{}, 4)

// The HTTP server removes multipart files on return. Take ownership of a
// private copy before replying, then upload without holding the request or
// a SQLite connection. A later submission can retry an unsuccessful upload.
func queueReplay(id int64, mode string, header *multipart.FileHeader) {
	done := make(chan struct{})
	if _, busy := replayUploads.LoadOrStore(id, done); busy {
		return
	}
	finish := func(err error) {
		if err != nil {
			log.Printf("Could not save the replay for match %d: %v", id, err)
		}
		replayUploads.Delete(id)
		close(done)
	}
	replay, err := copyReplay(header)
	if err != nil {
		finish(err)
		return
	}
	client, bucket, endpoint, update := s3Client, s3ReplayBucket, s3Endpoint, execUpdateMatchReplayStmt
	go func() {
		defer os.Remove(replay.Name())
		defer replay.Close()
		replaySlots <- struct{}{}
		defer func() { <-replaySlots }()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		key := "replay/" + matchAttachmentStem(mode, id) + ".reese"
		_, err := client.PutObject(ctx, &s3.PutObjectInput{
			Bucket: &bucket, Key: &key, Body: replay, ACL: types.ObjectCannedACLPublicRead,
		})
		if err == nil {
			replayURL := (&url.URL{Scheme: "https", Host: endpoint, Path: key}).String()
			_, err = update.ExecContext(ctx, replayURL, id)
		}
		finish(err)
	}()
}

func copyReplay(header *multipart.FileHeader) (*os.File, error) {
	src, err := header.Open()
	if err != nil {
		return nil, err
	}
	defer src.Close()
	f, err := os.CreateTemp("", "tavernkeep-*.reese")
	if err != nil {
		return nil, err
	}
	if _, err = io.Copy(f, src); err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.Close()
		os.Remove(f.Name())
		return nil, err
	}
	return f, nil
}
