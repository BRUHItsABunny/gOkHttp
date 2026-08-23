package gokhttp_client

import (
	"fmt"
	"reflect"
)

// innermostTransport walks down the .Transport chain of an *http.Client (or any transport that
// wraps another one, like oohttp.StdlibTransport or the gokhttp_ja3spoof transports) and returns
// the addressable struct value of the transport that actually talks to the network.
func innermostTransport(clientOrTransport any, depth int) (reflect.Value, error) {
	var (
		ok                  bool
		clientOrTransportRV reflect.Value
	)
	clientOrTransportRV, ok = clientOrTransport.(reflect.Value)
	if !ok {
		clientOrTransportRV = reflect.ValueOf(clientOrTransport)
	}

	if clientOrTransportRV.Kind() != reflect.Ptr || clientOrTransportRV.IsNil() {
		return reflect.Value{}, fmt.Errorf("expected non-nil pointer to struct")
	}

	clientOrTransportElem := clientOrTransportRV.Elem()
	if clientOrTransportElem.Kind() != reflect.Struct {
		return reflect.Value{}, fmt.Errorf("expected pointer to struct")
	}

	transportField := clientOrTransportElem.FieldByName("Transport")
	if transportField.Kind() == reflect.Interface {
		transportField = transportField.Elem()
	}

	if !transportField.IsValid() {
		// No more transports to unwrap, this is the one doing the dialing.
		return clientOrTransportElem, nil
	}

	if transportField.Kind() == reflect.Ptr {
		if transportField.IsNil() {
			return reflect.Value{}, fmt.Errorf("transport field is nil")
		}
		return innermostTransport(transportField, depth+1)
	} else if transportField.Kind() == reflect.Struct {
		return innermostTransport(transportField.Addr(), depth+1)
	}
	return reflect.Value{}, fmt.Errorf("transport field is not a struct or pointer to struct")
}

// settableFuncField returns the named field when it exists, is a settable func and has the
// amount of inputs and outputs we expect it to have.
func settableFuncField(transport reflect.Value, name string, numIn, numOut int) (reflect.Value, bool) {
	field := transport.FieldByName(name)
	if !field.IsValid() || field.Kind() != reflect.Func || !field.CanSet() {
		return reflect.Value{}, false
	}
	fieldType := field.Type()
	if fieldType.NumIn() != numIn || fieldType.NumOut() != numOut {
		return reflect.Value{}, false
	}
	return field, true
}
