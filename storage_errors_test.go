package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestWriteStorageHidesInternalErrors prevents driver details from reaching API clients.
func TestWriteStorageHidesInternalErrors(t *testing.T) {
	recorder := httptest.NewRecorder()
	writeStorage(recorder, errors.New("query failed: private_table.secret_column"))

	if recorder.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d, want %d", recorder.Code, http.StatusInternalServerError)
	}

	if strings.Contains(recorder.Body.String(), "private_table") || strings.Contains(recorder.Body.String(), "secret_column") {
		t.Fatalf("response exposes internal storage error: %s", recorder.Body.String())
	}
}
