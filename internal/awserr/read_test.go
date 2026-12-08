package awserr_test

import (
	"net/http"
	"testing"

	"github.com/kylecannon/gostack/internal/awserr"
	"github.com/stretchr/testify/assert"
)

// errorTypeHeader is the header a rest-json answer names its error type in.
const errorTypeHeader = "X-Amzn-Errortype"

// garbage is a body that is no error document.
const garbage = "oops"

func Test_Read(t *testing.T) {
	tests := []struct {
		name       string
		giveHeader http.Header
		giveBody   string
		want       awserr.Error
	}{
		{
			name:     "json type with namespace",
			giveBody: `{"__type":"com.amazonaws.dynamodb.v20120810#ResourceNotFoundException","message":"not found"}`,
			want:     awserr.Error{Code: "ResourceNotFoundException", Message: "not found", StatusCode: 400},
		},
		{
			name:     "json code and capital Message",
			giveBody: `{"code":"InvalidRequest","Message":"bad"}`,
			want:     awserr.Error{Code: "InvalidRequest", Message: "bad", StatusCode: 400},
		},
		{
			name: "header wins, detail after colon dropped",
			giveHeader: http.Header{
				errorTypeHeader:      {"ResourceNotFoundException:http://internal.amazon.com/"},
				"X-Amzn-Query-Error": {"AWS.SimpleQueueService.NonExistentQueue;Sender"},
			},
			giveBody: `{"__type":"Other","message":"m"}`,
			want: awserr.Error{
				Code: "ResourceNotFoundException", Message: "m", StatusCode: 400,
				QueryCode: "AWS.SimpleQueueService.NonExistentQueue",
			},
		},
		{
			name: "query ErrorResponse",
			giveBody: `<ErrorResponse xmlns="http://sns.amazonaws.com/doc/2010-03-31/"><Error><Type>Sender</Type>` +
				`<Code>NotFound</Code><Message>Topic does not exist</Message></Error><RequestId>r</RequestId></ErrorResponse>`,
			want: awserr.Error{Code: "NotFound", Message: "Topic does not exist", StatusCode: 400},
		},
		{
			name: "rest-xml Error root",
			giveBody: `<?xml version="1.0" encoding="UTF-8"?>` + "\n" +
				`<Error><Code>NoSuchBucket</Code><Message>The specified bucket does not exist</Message>` +
				`<BucketName>b</BucketName></Error>`,
			want: awserr.Error{Code: "NoSuchBucket", Message: "The specified bucket does not exist", StatusCode: 400},
		},
		{name: "empty body", want: awserr.Error{Code: "400", Message: "Bad Request", StatusCode: 400}},
		{name: "not a document", giveBody: garbage, want: awserr.Error{Code: "400", Message: "Bad Request", StatusCode: 400}},
		{
			name:       "json empty body keeps an empty message",
			giveHeader: http.Header{"Content-Type": {"application/x-amz-json-1.0"}},
			want:       awserr.Error{Code: "400", StatusCode: 400},
		},
		{
			name:       "json body that is not a document is the message",
			giveHeader: http.Header{"Content-Type": {"application/json"}},
			giveBody:   garbage,
			want:       awserr.Error{Code: "400", Message: garbage, StatusCode: 400},
		},
		{
			name:     "json without a type",
			giveBody: `{"message":"no type"}`,
			want:     awserr.Error{Code: "400", Message: "no type", StatusCode: 400},
		},
		{
			name:       "header names the code of an empty body",
			giveHeader: http.Header{errorTypeHeader: {"ThrottlingException"}},
			want:       awserr.Error{Code: "ThrottlingException", StatusCode: 400},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			header := tt.giveHeader
			if header == nil {
				header = http.Header{}
			}

			got := awserr.Read(http.StatusBadRequest, header, []byte(tt.giveBody))
			assert.Equal(t, tt.want, *got)
		})
	}
}

func TestUntyped(t *testing.T) {
	assert.True(t, awserr.Read(http.StatusNotFound, http.Header{}, nil).Untyped())
	assert.False(t, awserr.Read(http.StatusNotFound, http.Header{}, []byte(`{"__type":"NotFound"}`)).Untyped())
}
