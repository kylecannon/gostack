package main

import (
	"encoding/base64"
	"reflect"
	"strings"
	"time"
)

// unionMember is the infix of the SDK's union member types:
// types.AttributeValueMemberS is member S of the AttributeValue union.
const unionMember = "Member"

// toTree turns an SDK input, output or error into plain data: maps with string
// keys, slices, strings, numbers, booleans and time.Time, so that two answers
// compare and print alike. It reads exported fields only and drops
// ResultMetadata, which holds the request id. A nil pointer, map or slice
// field is left out; an empty but present list stays, because the wire told
// the two apart. A union member becomes a one-key map named for the member,
// which writes an AttributeValue as DynamoDB JSON: {"S": "x"}. Bytes are
// written in base64.
func toTree(v any) any {
	return treeOf(reflect.ValueOf(v))
}

func treeOf(v reflect.Value) any {
	switch v.Kind() {
	case reflect.Invalid:
		return nil
	case reflect.Pointer:
		if v.IsNil() {
			return nil
		}

		return treeOf(v.Elem())
	case reflect.Interface:
		if v.IsNil() {
			return nil
		}

		return unionOf(v.Elem())
	case reflect.Struct:
		if t, ok := reflect.TypeAssert[time.Time](v); ok {
			return t
		}

		return structOf(v)
	case reflect.Map:
		return mapOf(v)
	case reflect.Slice, reflect.Array:
		return sliceOf(v)
	case reflect.String:
		return v.String()
	case reflect.Bool:
		return v.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return v.Uint()
	case reflect.Float32, reflect.Float64:
		return v.Float()
	default:
		return v.Type().String()
	}
}

// unionOf writes an interface value. A union member (a struct named
// ...Member<Name> with one Value field) becomes {"<Name>": value}; anything
// else is written as its dynamic value.
func unionOf(v reflect.Value) any {
	elem := v
	if elem.Kind() == reflect.Pointer {
		if elem.IsNil() {
			return nil
		}

		elem = elem.Elem()
	}

	name := elem.Type().Name()

	_, member, found := strings.CutLast(name, unionMember)
	if !found || elem.Kind() != reflect.Struct {
		return treeOf(v)
	}

	value := elem.FieldByName("Value")
	if !value.IsValid() {
		return treeOf(v)
	}

	return map[string]any{member: treeOf(value)}
}

func structOf(v reflect.Value) any {
	out := map[string]any{}
	t := v.Type()

	for i := range t.NumField() {
		f := t.Field(i)
		if !f.IsExported() || f.Name == "ResultMetadata" {
			continue
		}

		if x := treeOf(v.Field(i)); x != nil {
			out[f.Name] = x
		}
	}

	return out
}

func mapOf(v reflect.Value) any {
	if v.IsNil() {
		return nil
	}

	out := make(map[string]any, v.Len())

	iter := v.MapRange()
	for iter.Next() {
		k := iter.Key()
		if k.Kind() != reflect.String {
			continue
		}

		out[k.String()] = treeOf(iter.Value())
	}

	return out
}

func sliceOf(v reflect.Value) any {
	if v.Kind() == reflect.Slice && v.IsNil() {
		return nil
	}

	if v.Type().Elem().Kind() == reflect.Uint8 && v.Kind() == reflect.Slice {
		return base64.StdEncoding.EncodeToString(v.Bytes())
	}

	out := make([]any, v.Len())
	for i := range v.Len() {
		out[i] = treeOf(v.Index(i))
	}

	return out
}
