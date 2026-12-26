package ident

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
)

// required lists the types whose zero value means "not given". PublicDir is
// absent on purpose: its zero value is a valid directory.
var required = map[reflect.Type]bool{
	reflect.TypeFor[Domain]():       true,
	reflect.TypeFor[SiteUser]():     true,
	reflect.TypeFor[DBName]():       true,
	reflect.TypeFor[PHPVersion]():   true,
	reflect.TypeFor[PHPExtension](): true,
	reflect.TypeFor[RedisName]():    true,
	reflect.TypeFor[ProgramName]():  true,
	reflect.TypeFor[Port]():         true,
	reflect.TypeFor[CronExpr]():     true,
	reflect.TypeFor[ProxyTarget]():  true,
	reflect.TypeFor[SSHKey]():       true,
	reflect.TypeFor[Email]():        true,
}

// RequireSet walks a decoded value and returns an error naming the first
// required identifier that was left unset. Nil pointers, and fields tagged
// omitempty or omitzero that hold their zero value, are optional.
func RequireSet(v any) error {
	return requireSet(reflect.ValueOf(v), "")
}

func requireSet(v reflect.Value, path string) error {
	if !v.IsValid() {
		return nil
	}
	if required[v.Type()] {
		if !v.IsZero() {
			return nil
		}
		if path == "" {
			path = "value"
		}
		return errors.New(path + " is required")
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		if !v.IsNil() {
			return requireSet(v.Elem(), path)
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			if err := requireSet(v.Index(i), fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	case reflect.Map:
		for it := v.MapRange(); it.Next(); {
			entry := fmt.Sprintf("%s[%s]", path, quoteKey(it.Key()))
			if err := requireSet(it.Key(), entry); err != nil {
				return err
			}
			if err := requireSet(it.Value(), entry); err != nil {
				return err
			}
		}
	case reflect.Struct:
		return requireFields(v, path)
	}
	return nil
}

// quoteKey renders a map key for an error message. String keys come from the
// request, so they are quoted and truncated like any rejected input.
func quoteKey(key reflect.Value) string {
	if key.Kind() == reflect.String {
		return quote(key.String())
	}
	return fmt.Sprint(key)
}

func requireFields(v reflect.Value, path string) error {
	for i := range v.NumField() {
		field := v.Type().Field(i)
		// encoding/json also fills fields promoted from unexported embedded structs.
		if !field.IsExported() && !field.Anonymous {
			continue
		}
		tag := field.Tag.Get("json")
		if tag == "-" {
			continue
		}
		name, options, _ := strings.Cut(tag, ",")
		opts := strings.Split(options, ",")
		optional := slices.Contains(opts, "omitempty") || slices.Contains(opts, "omitzero")
		if optional && v.Field(i).IsZero() {
			continue
		}
		sub := path
		if name != "" || !field.Anonymous {
			if name == "" {
				name = field.Name
			}
			sub = strings.TrimPrefix(path+"."+name, ".")
		}
		if err := requireSet(v.Field(i), sub); err != nil {
			return err
		}
	}
	return nil
}
