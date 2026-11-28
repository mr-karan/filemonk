package web

import (
	"reflect"
	"testing"

	"github.com/mr-karan/filemonk/internal/auth"
	"github.com/mr-karan/filemonk/internal/config"
	"github.com/mr-karan/filemonk/internal/ratelimit"
	"github.com/mr-karan/filemonk/internal/repository"
	"github.com/mr-karan/filemonk/internal/service"
)

func TestNewServerCopiesEveryDependency(t *testing.T) {
	var deps Deps
	fields := reflect.ValueOf(&deps).Elem()
	for i := range fields.NumField() {
		field := fields.Field(i)
		switch field.Kind() {
		case reflect.Pointer:
			field.Set(reflect.New(field.Type().Elem()))
		case reflect.String:
			field.SetString(fields.Type().Field(i).Name)
		case reflect.Bool:
			field.SetBool(true)
		default:
			switch field.Type() {
			case reflect.TypeFor[config.SystemInfo]():
				field.Set(reflect.ValueOf(config.SystemInfo{Sections: []config.SystemSection{{}}}))
			case reflect.TypeFor[service.PasswordLogin]():
				field.Set(reflect.ValueOf(service.PasswordLogin{
					Users: new(repository.UserRepository), Tokens: new(repository.TokenRepository),
					JWT: new(auth.JWTManager), Attempts: new(ratelimit.Limiter),
				}))
			default:
				t.Fatalf("populate Deps.%s in this test", fields.Type().Field(i).Name)
			}
		}
	}

	server, err := NewServer(deps)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}

	got := reflect.ValueOf(server.deps)
	for i := range fields.NumField() {
		if !reflect.DeepEqual(got.Field(i).Interface(), fields.Field(i).Interface()) {
			t.Errorf("NewServer did not retain Deps.%s", fields.Type().Field(i).Name)
		}
	}
}
