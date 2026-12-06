package lambda

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Test_runtimeImage: every runtime a function may name runs in the image
// LocalStack's IMAGE_MAPPING gives it.
func Test_runtimeImage(t *testing.T) {
	want := map[string]string{
		"nodejs24.x": "nodejs:24", "nodejs22.x": "nodejs:22", "nodejs20.x": "nodejs:20", "nodejs18.x": "nodejs:18",
		"nodejs16.x": "nodejs:16", "nodejs14.x": "nodejs:14", "nodejs12.x": "nodejs:12",
		"python3.14": "python:3.14", "python3.13": "python:3.13", "python3.12": "python:3.12",
		"python3.11": "python:3.11", "python3.10": "python:3.10", "python3.9": "python:3.9",
		"python3.8": "python:3.8", "python3.7": "python:3.7",
		"java25": "java:25", "java21": "java:21", "java17": "java:17", "java11": "java:11",
		"java8.al2": "java:8.al2", "java8": "java:8",
		"dotnet10": "dotnet:10", "dotnet8": "dotnet:8", "dotnet6": "dotnet:6", "dotnetcore3.1": "dotnet:core3.1",
		"go1.x":   "go:1",
		"ruby3.4": "ruby:3.4", "ruby3.3": "ruby:3.3", "ruby3.2": "ruby:3.2", "ruby2.7": "ruby:2.7",
		"provided.al2023": "provided:al2023", "provided.al2": "provided:al2", "provided": "provided:alami",
	}
	require.Len(t, want, len(allRuntimes), "every runtime has a row")

	for runtime, tag := range want {
		got, err := runtimeImage(runtime)
		require.NoError(t, err, runtime)
		assert.Equal(t, imagePrefix+tag, got, runtime)
	}

	_, err := runtimeImage("cobol")
	require.EqualError(t, err, "ValueError: Unsupported runtime cobol!")
}
