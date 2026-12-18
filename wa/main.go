package main

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"go.mau.fi/whatsmeow"
)

type apiServer struct{ manager *Manager; secret string }

func validASCIIDigits(value string, min, max int) bool {
	if len(value) < min || len(value) > max {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < '0' || value[i] > '9' {
			return false
		}
	}
	return true
}

func validPhoneNumber(value string) bool {
	return validASCIIDigits(value, 8, 15) && !strings.HasPrefix(value, "0")
}

func validProfileName(value string) bool {
	value = strings.TrimSpace(value)
	runes := []rune(value)
	if len(runes) < 2 || len(runes) > 25 || validASCIIDigits(value, 6, 6) {
		return false
	}
	for _, char := range runes {
		if unicode.IsControl(char) {
			return false
		}
	}
	return true
}

func validLinkCode(value string) bool {
	if len(value) != 8 {
		return false
	}
	for i := 0; i < len(value); i++ {
		char := value[i]
		if !(char >= 'A' && char <= 'Z') && !(char >= '0' && char <= '9') {
			return false
		}
	}
	return true
}
func writeJSON(w http.ResponseWriter,status int,value any){w.Header().Set("Content-Type","application/json");w.WriteHeader(status);_ = json.NewEncoder(w).Encode(value)}
func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return errors.New("request must contain exactly one JSON value")
		}
		return err
	}
	return nil
}

func writeWAError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	body := map[string]any{"error": err.Error()}
	switch {
	case errors.Is(err, whatsmeow.ErrPhoneOccupied):
		status = http.StatusConflict
	case errors.Is(err, whatsmeow.ErrInvalidCode):
		status = http.StatusUnprocessableEntity
	case errors.Is(err, whatsmeow.ErrCodeExpired):
		status = http.StatusGone
	case errors.Is(err, whatsmeow.ErrTemporarilyUnavailable):
		status = http.StatusTooManyRequests
		if marker := "retry_after="; strings.Contains(err.Error(), marker) {
			value := strings.SplitN(strings.SplitN(err.Error(), marker, 2)[1], ")", 2)[0]
			if seconds, parseErr := strconv.Atoi(value); parseErr == nil && seconds > 0 {
				body["retry_after"] = seconds
				w.Header().Set("Retry-After", strconv.Itoa(seconds))
			}
		}
	case errors.Is(err, whatsmeow.ErrAttestation):
		status = http.StatusServiceUnavailable
	}
	writeJSON(w, status, body)
}
func (s *apiServer) authorize(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		provided := []byte(r.Header.Get("X-Internal-Secret"))
		expected := []byte(s.secret)
		if len(expected) == 0 || !hmac.Equal(provided, expected) {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		next(w, r)
	}
}
func(s *apiServer)routes()http.Handler{
	mux:=http.NewServeMux()
	mux.HandleFunc("GET /healthz",func(w http.ResponseWriter,r *http.Request){writeJSON(w,200,map[string]string{"status":"ok"})})
	mux.HandleFunc("POST /api/request-code",s.authorize(func(w http.ResponseWriter,r *http.Request){
		var in struct{TelegramID int64 `json:"telegram_id"`;Phone string `json:"phone"`;Method string `json:"method"`}
		if err:=decodeJSON(r,&in);err!=nil||in.TelegramID<=0||!validPhoneNumber(in.Phone)||(in.Method!="sms"&&in.Method!="voice"){writeJSON(w,400,map[string]string{"error":"invalid request"});return}
		ctx,cancel:=context.WithTimeout(r.Context(),35*time.Second);defer cancel()
		if err := s.manager.RequestCode(ctx, in.TelegramID, in.Phone, in.Method); err != nil {
			writeWAError(w, err)
			return
		}
		writeJSON(w,200,map[string]string{"status":"code_requested"})
	}))
	mux.HandleFunc("POST /api/register",s.authorize(func(w http.ResponseWriter,r *http.Request){
		var in struct{TelegramID int64 `json:"telegram_id"`;Phone string `json:"phone"`;Code string `json:"code"`;Name string `json:"name"`}
		if err:=decodeJSON(r,&in);err!=nil||in.TelegramID<=0||!validPhoneNumber(in.Phone)||!validASCIIDigits(in.Code,6,6){writeJSON(w,400,map[string]string{"error":"invalid request"});return};if in.Name==""{in.Name="User"}
		in.Name = strings.TrimSpace(in.Name)
		if !validProfileName(in.Name) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid profile name"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 80*time.Second)
		defer cancel()
		deviceID, err := s.manager.Register(ctx, in.TelegramID, in.Phone, in.Code, in.Name)
		if err != nil {
			writeWAError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "registered", "device_id": deviceID})
	}))
	mux.HandleFunc("POST /api/set-name",s.authorize(func(w http.ResponseWriter,r *http.Request){
		var in struct{TelegramID int64 `json:"telegram_id"`;Name string `json:"name"`}
		if err := decodeJSON(r, &in); err != nil || in.TelegramID <= 0 {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid request"})
			return
		}
		in.Name = strings.TrimSpace(in.Name)
		if !validProfileName(in.Name) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid profile name"})
			return
		}
		ctx,cancel:=context.WithTimeout(r.Context(),15*time.Second);defer cancel();if err := s.manager.SetName(ctx, in.TelegramID, in.Name); err != nil {
			writeWAError(w, err)
			return
		};writeJSON(w,200,map[string]string{"status":"updated"})
	}))
	mux.HandleFunc("POST /api/approve-link",s.authorize(func(w http.ResponseWriter,r *http.Request){
		var in struct{TelegramID int64 `json:"telegram_id"`;Code string `json:"code"`}
		if err:=decodeJSON(r,&in);err!=nil||in.TelegramID<=0{writeJSON(w,400,map[string]string{"error":"invalid request"});return}
		in.Code = strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(in.Code), "-", ""), " ", ""))
		if !validLinkCode(in.Code) { writeJSON(w,400,map[string]string{"error":"invalid request"}); return }
		ctx,cancel:=context.WithTimeout(r.Context(),20*time.Second);defer cancel();if err := s.manager.ApproveLink(ctx, in.TelegramID, in.Code); err != nil {
			writeWAError(w, err)
			return
		};writeJSON(w,200,map[string]string{"status":"approval_sent"})
	}))
	mux.HandleFunc("POST /api/logout",s.authorize(func(w http.ResponseWriter,r *http.Request){
		var in struct{TelegramID int64 `json:"telegram_id"`}
		if err:=decodeJSON(r,&in);err!=nil||in.TelegramID<=0{writeJSON(w,400,map[string]string{"error":"invalid request"});return}
		ctx,cancel:=context.WithTimeout(r.Context(),20*time.Second);defer cancel();if err := s.manager.Logout(ctx, in.TelegramID); err != nil {
			writeWAError(w, err)
			return
		};writeJSON(w,200,map[string]string{"status":"logged_out"})
	}))
	mux.HandleFunc("GET /api/status/{id}",s.authorize(func(w http.ResponseWriter,r *http.Request){id,err:=strconv.ParseInt(r.PathValue("id"),10,64);if err!=nil||id<=0{writeJSON(w,400,map[string]string{"error":"invalid id"});return};writeJSON(w,200,s.manager.Status(id))}))
	return mux
}
func main(){
	dbURL,secret:=os.Getenv("DATABASE_URL"),os.Getenv("INTERNAL_SECRET");callback:=os.Getenv("PYTHON_INTERNAL_URL");if callback==""{callback="http://127.0.0.1:8000"}
	if dbURL==""||secret==""{log.Fatal("DATABASE_URL and INTERNAL_SECRET are required")}
	ctx,stop:=signal.NotifyContext(context.Background(),os.Interrupt,syscall.SIGTERM);defer stop()
	time.Sleep(2*time.Second)
	manager,err:=NewManager(ctx,dbURL,callback,secret);if err!=nil{log.Fatalf("initialize sidecar: %v",err)};defer func(){if err:=manager.Close();err!=nil{log.Printf("close manager: %v",err)}}()
	port:=os.Getenv("WA_SIDECAR_PORT");if port==""{port="8765"};server:=&http.Server{Addr:net.JoinHostPort("127.0.0.1",port),Handler:(&apiServer{manager:manager,secret:secret}).routes(),ReadHeaderTimeout:5*time.Second}
	go func(){<-ctx.Done();shutdownCtx,cancel:=context.WithTimeout(context.Background(),10*time.Second);defer cancel();_ = server.Shutdown(shutdownCtx)}()
	log.Printf("WhatsApp sidecar listening on 127.0.0.1:%s",port)
	if err:=server.ListenAndServe();err!=nil&&!errors.Is(err,http.ErrServerClosed){log.Fatal(err)}
}
