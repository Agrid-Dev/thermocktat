package bacnetctrl

import (
	"context"
	"fmt"
	"math"
	"net"
	"testing"
	"time"

	"github.com/ulbios/bacnet"
	"github.com/ulbios/bacnet/objects"
	"github.com/ulbios/bacnet/plumbing"
	"github.com/ulbios/bacnet/services"

	"github.com/Agrid-Dev/thermocktat/internal/testutil"
	"github.com/Agrid-Dev/thermocktat/internal/thermostat"
)

// --- helpers ---

func findFreeUDPAddr(t *testing.T) string {
	t.Helper()
	l, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free udp addr: %v", err)
	}
	a := l.LocalAddr().String()
	_ = l.Close()
	return a
}

// startController creates a controller with a FakeThermostatService and returns
// a connected UDP conn and cleanup function. Optional setup functions run on the
// fake BEFORE the controller starts to avoid data races.
func startController(t *testing.T, opts ...func(*testutil.FakeThermostatService)) (*testutil.FakeThermostatService, *net.UDPConn, func()) {
	t.Helper()
	fake := testutil.NewFakeThermostatService()
	for _, opt := range opts {
		opt(fake)
	}
	addr := findFreeUDPAddr(t)

	ctrl, err := New(fake, Config{
		DeviceID:       "test-dev",
		DeviceInstance: 42,
		Addr:           addr,
	}, nil)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	go func() { _ = ctrl.Run(ctx) }()
	time.Sleep(50 * time.Millisecond)

	serverAddr, _ := net.ResolveUDPAddr("udp4", addr)
	conn, err := net.DialUDP("udp4", nil, serverAddr)
	if err != nil {
		cancel()
		t.Fatalf("dial: %v", err)
	}

	cleanup := func() {
		conn.Close()
		cancel()
	}
	return fake, conn, cleanup
}

// sendAndReceive sends data and reads the response with a timeout.
func sendAndReceive(t *testing.T, conn *net.UDPConn, data []byte) []byte {
	t.Helper()
	if _, err := conn.Write(data); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
	buf := make([]byte, 2048)
	n, err := conn.Read(buf)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	return buf[:n]
}

func buildReadProperty(objectType uint16, instance uint32, propertyId uint8) []byte {
	b, err := bacnet.NewReadProperty(objectType, instance, propertyId)
	if err != nil {
		panic(err)
	}
	return b
}

func buildWriteProperty(objectType uint16, instance uint32, propertyId uint8, value float32) []byte {
	b, err := bacnet.NewWriteProperty(objectType, instance, propertyId, value)
	if err != nil {
		panic(err)
	}
	return b
}

// buildWritePropertyValue builds a WriteProperty request whose PresentValue is
// the given application-tagged object, so tests can exercise the non-Real
// datatypes (Enumerated, Unsigned, Signed) a conformant client encodes per
// object type. Mirrors services.ConfirmedWritePropertyObjects, swapping only the
// value object at index 3.
func buildWritePropertyValue(t *testing.T, objType uint16, instance uint32, value objects.APDUPayload) []byte {
	t.Helper()
	bvlc := plumbing.NewBVLC(plumbing.BVLCFuncUnicast)
	npdu := plumbing.NewNPDU(false, false, false, true)
	c := services.NewConfirmedWriteProperty(bvlc, npdu)
	c.APDU.Service = services.ServiceConfirmedWriteProperty
	c.APDU.MaxSize = 5
	c.APDU.InvokeID = 1
	c.APDU.Objects = []objects.APDUPayload{
		objects.EncObjectIdentifier(true, 0, objType, instance),
		objects.EncPropertyIdentifier(true, 1, objects.PropertyIdPresentValue),
		objects.EncOpeningTag(3),
		value,
		objects.EncNull(),
		objects.EncClosingTag(3),
		objects.EncPriority(true, 4, 16),
	}
	c.SetLength()
	b, err := c.MarshalBinary()
	if err != nil {
		t.Fatalf("marshal typed write property: %v", err)
	}
	return b
}

// encSignedInteger encodes a one-byte application-tagged Signed integer, matching
// how bacpypes3 encodes a small Python int on the wire.
func encSignedInteger(v int8) *objects.Object {
	return &objects.Object{
		TagNumber: objects.TagSignedInteger,
		TagClass:  false,
		Length:    1,
		Data:      []byte{byte(v)},
	}
}

func buildWhoIs() []byte {
	bvlc := plumbing.NewBVLC(plumbing.BVLCFuncUnicast)
	npdu := plumbing.NewNPDU(false, false, false, false)
	apdu := plumbing.NewAPDU(plumbing.UnConfirmedReq, services.ServiceUnconfirmedWhoIs, nil)
	whois := &services.UnconfirmedWhoIs{BVLC: bvlc, NPDU: npdu, APDU: apdu}
	whois.SetLength()
	b, err := whois.MarshalBinary()
	if err != nil {
		panic(err)
	}
	return b
}

// complexACKValueObject extracts the PresentValue object from a ComplexACK.
//
// It parses the APDU directly (skipping the fixed BVLC(4)+NPDU(2) the controller
// emits) rather than via bacnet.Parse: the library's ComplexACK.UnmarshalBinary
// rejects any packet shorter than a 4-byte Real value, so it can't parse the
// Enumerated (1-byte) and Unsigned (2-byte) present-values we now emit. A real
// client stack (bacpypes3) parses them fine; this keeps the test able to as well.
func complexACKValueObject(t *testing.T, data []byte) *objects.Object {
	t.Helper()
	apdu := &plumbing.APDU{}
	if err := apdu.UnmarshalBinary(data[6:]); err != nil {
		t.Fatalf("parse APDU: %v", err)
	}
	// Objects after parsing (opening/closing tags dropped):
	// [0] ObjectIdentifier, [1] PropertyIdentifier, [2] value.
	if len(apdu.Objects) < 3 {
		t.Fatalf("APDU objects: got %d, want >= 3", len(apdu.Objects))
	}
	obj, ok := apdu.Objects[2].(*objects.Object)
	if !ok {
		t.Fatalf("value object: got %T, want *objects.Object", apdu.Objects[2])
	}
	return obj
}

// decodeValueByTag decodes a read PresentValue by its application tag, the way a
// client decodes a response whose datatype depends on the object type
// (Real / Enumerated / Unsigned).
func decodeValueByTag(obj *objects.Object) (float32, error) {
	switch obj.TagNumber {
	case objects.TagReal:
		return decodeReal(obj)
	case objects.TagEnumerated:
		v, err := objects.DecEnumerated(obj)
		return float32(v), err
	case objects.TagUnsignedInteger:
		v, err := objects.DecUnisgnedInteger(obj)
		return float32(v), err
	default:
		return 0, fmt.Errorf("unexpected value tag %d", obj.TagNumber)
	}
}

// parseComplexACKValue returns the PresentValue of a ComplexACK response.
func parseComplexACKValue(t *testing.T, data []byte) float32 {
	t.Helper()
	val, err := decodeValueByTag(complexACKValueObject(t, data))
	if err != nil {
		t.Fatalf("decode ComplexACK value: %v", err)
	}
	return val
}

// complexACKValueTag returns the application tag number of the PresentValue in a
// ComplexACK, so tests can assert the wire datatype per object type.
func complexACKValueTag(t *testing.T, data []byte) uint8 {
	t.Helper()
	return complexACKValueObject(t, data).TagNumber
}

// assertSimpleACK asserts the response is a SimpleACK for the given service.
func assertSimpleACK(t *testing.T, data []byte, service uint8) {
	t.Helper()
	pkt, err := bacnet.Parse(data)
	if err != nil {
		t.Fatalf("parse response: %v", err)
	}
	sack, ok := pkt.(*services.SimpleACK)
	if !ok {
		t.Fatalf("expected SimpleACK, got %T", pkt)
	}
	if sack.APDU.Service != service {
		t.Fatalf("SimpleACK service: got %d want %d", sack.APDU.Service, service)
	}
}

// assertErrorResponse asserts the response is an Error with the given class and code.
func assertErrorResponse(t *testing.T, data []byte, errClass, errCode uint8) {
	t.Helper()
	pkt, err := bacnet.Parse(data)
	if err != nil {
		t.Fatalf("parse response: %v", err)
	}
	errMsg, ok := pkt.(*services.Error)
	if !ok {
		t.Fatalf("expected Error, got %T", pkt)
	}
	dec, err := errMsg.Decode()
	if err != nil {
		t.Fatalf("decode Error: %v", err)
	}
	if dec.ErrorClass != errClass || dec.ErrorCode != errCode {
		t.Fatalf("Error class/code: got %d/%d want %d/%d", dec.ErrorClass, dec.ErrorCode, errClass, errCode)
	}
}

func almostEqual(a, b, epsilon float32) bool {
	return float32(math.Abs(float64(a-b))) < epsilon
}

// readValue is a helper that sends a ReadProperty and returns the float value.
func readValue(t *testing.T, conn *net.UDPConn, objType uint16, instance uint32) float32 {
	t.Helper()
	resp := sendAndReceive(t, conn, buildReadProperty(objType, instance, objects.PropertyIdPresentValue))
	return parseComplexACKValue(t, resp)
}

// writeValue sends a Real WriteProperty (for Analog objects) and asserts SimpleACK.
func writeValue(t *testing.T, conn *net.UDPConn, objType uint16, instance uint32, value float32) {
	t.Helper()
	resp := sendAndReceive(t, conn, buildWriteProperty(objType, instance, objects.PropertyIdPresentValue, value))
	assertSimpleACK(t, resp, services.ServiceConfirmedWriteProperty)
}

// writeEnumerated sends an Enumerated WriteProperty (for Binary Value, i.e.
// BinaryPV) and asserts SimpleACK.
func writeEnumerated(t *testing.T, conn *net.UDPConn, objType uint16, instance uint32, value uint8) {
	t.Helper()
	resp := sendAndReceive(t, conn, buildWritePropertyValue(t, objType, instance, objects.EncEnumerated(value)))
	assertSimpleACK(t, resp, services.ServiceConfirmedWriteProperty)
}

// writeUnsigned sends an Unsigned WriteProperty (for Multi-State Value) and
// asserts SimpleACK.
func writeUnsigned(t *testing.T, conn *net.UDPConn, objType uint16, instance uint32, value uint16) {
	t.Helper()
	resp := sendAndReceive(t, conn, buildWritePropertyValue(t, objType, instance, objects.EncUnsignedInteger16(value)))
	assertSimpleACK(t, resp, services.ServiceConfirmedWriteProperty)
}

// --- Who-Is / I-Am ---

func TestWhoIs_IAm(t *testing.T) {
	_, conn, cleanup := startController(t)
	defer cleanup()

	resp := sendAndReceive(t, conn, buildWhoIs())

	pkt, err := bacnet.Parse(resp)
	if err != nil {
		t.Fatalf("parse I-Am: %v", err)
	}
	iam, ok := pkt.(*services.UnconfirmedIAm)
	if !ok {
		t.Fatalf("expected I-Am, got %T", pkt)
	}
	// Use our own decoder because the library's DecObjectIdentifier has a bit-shift bug.
	if len(iam.APDU.Objects) < 1 {
		t.Fatal("I-Am: no objects")
	}
	_, instN, err := decodeObjectIdentifier(iam.APDU.Objects[0])
	if err != nil {
		t.Fatalf("decode I-Am object: %v", err)
	}
	if instN != 42 {
		t.Fatalf("device instance: got %d want 42", instN)
	}
}

// --- ReadProperty ---
// Initial values are set via startController opts (before the controller goroutine starts)
// to avoid data races between the test goroutine and the controller goroutine.

func TestReadProperty_AmbientTemperature(t *testing.T) {
	_, conn, cleanup := startController(t, func(f *testutil.FakeThermostatService) {
		f.S.AmbientTemperature = 21.5
	})
	defer cleanup()

	val := readValue(t, conn, objects.ObjectTypeAnalogInput, 0)
	if !almostEqual(val, 21.5, 0.01) {
		t.Fatalf("ambient_temperature: got %f want 21.5", val)
	}
}

func TestReadProperty_TemperatureSetpoint(t *testing.T) {
	_, conn, cleanup := startController(t) // default: 22.0
	defer cleanup()

	val := readValue(t, conn, ObjectTypeAnalogValue, 0)
	if !almostEqual(val, 22.0, 0.01) {
		t.Fatalf("setpoint: got %f want 22.0", val)
	}
}

func TestReadProperty_TemperatureSetpointMin(t *testing.T) {
	_, conn, cleanup := startController(t) // default: 16.0
	defer cleanup()

	val := readValue(t, conn, ObjectTypeAnalogValue, 1)
	if !almostEqual(val, 16.0, 0.01) {
		t.Fatalf("setpoint_min: got %f want 16.0", val)
	}
}

func TestReadProperty_TemperatureSetpointMax(t *testing.T) {
	_, conn, cleanup := startController(t) // default: 28.0
	defer cleanup()

	val := readValue(t, conn, ObjectTypeAnalogValue, 2)
	if !almostEqual(val, 28.0, 0.01) {
		t.Fatalf("setpoint_max: got %f want 28.0", val)
	}
}

func TestReadProperty_Enabled(t *testing.T) {
	// Default: enabled=true
	_, conn, cleanup := startController(t)
	defer cleanup()

	val := readValue(t, conn, ObjectTypeBinaryValue, 0)
	if val != 1 {
		t.Fatalf("enabled=true: got %f want 1", val)
	}
}

func TestReadProperty_Mode(t *testing.T) {
	_, conn, cleanup := startController(t, func(f *testutil.FakeThermostatService) {
		f.S.Mode = thermostat.ModeCool // 2
	})
	defer cleanup()

	val := readValue(t, conn, ObjectTypeMultiStateValue, 0)
	if val != 2 {
		t.Fatalf("mode: got %f want 2", val)
	}
}

func TestReadProperty_FanSpeed(t *testing.T) {
	_, conn, cleanup := startController(t, func(f *testutil.FakeThermostatService) {
		f.S.FanSpeed = thermostat.FanHigh // 4
	})
	defer cleanup()

	val := readValue(t, conn, ObjectTypeMultiStateValue, 1)
	if val != 4 {
		t.Fatalf("fan_speed: got %f want 4", val)
	}
}

// --- WriteProperty ---
// Writes are verified via ReadProperty read-back rather than checking fake internals,
// since the controller goroutine and test goroutine share the fake without a mutex.

func TestWriteProperty_TemperatureSetpoint(t *testing.T) {
	_, conn, cleanup := startController(t)
	defer cleanup()

	writeValue(t, conn, ObjectTypeAnalogValue, 0, 24.5)
	val := readValue(t, conn, ObjectTypeAnalogValue, 0)
	if !almostEqual(val, 24.5, 0.01) {
		t.Fatalf("setpoint: got %f want 24.5", val)
	}
}

func TestWriteProperty_Enabled(t *testing.T) {
	// A Binary Value is written as an Enumerated (BinaryPV).
	_, conn, cleanup := startController(t)
	defer cleanup()

	writeEnumerated(t, conn, ObjectTypeBinaryValue, 0, 0)
	val := readValue(t, conn, ObjectTypeBinaryValue, 0)
	if val != 0 {
		t.Fatalf("enabled: got %f want 0", val)
	}
}

func TestWriteProperty_Mode(t *testing.T) {
	// A Multi-State Value is written as an Unsigned.
	_, conn, cleanup := startController(t)
	defer cleanup()

	writeUnsigned(t, conn, ObjectTypeMultiStateValue, 0, 1) // ModeHeat
	val := readValue(t, conn, ObjectTypeMultiStateValue, 0)
	if val != 1 {
		t.Fatalf("mode: got %f want 1 (heat)", val)
	}
}

func TestWriteProperty_FanSpeed(t *testing.T) {
	_, conn, cleanup := startController(t)
	defer cleanup()

	writeUnsigned(t, conn, ObjectTypeMultiStateValue, 1, 3) // FanMedium
	val := readValue(t, conn, ObjectTypeMultiStateValue, 1)
	if val != 3 {
		t.Fatalf("fan_speed: got %f want 3 (medium)", val)
	}
}

func TestWriteProperty_SetpointMin(t *testing.T) {
	_, conn, cleanup := startController(t)
	defer cleanup()

	writeValue(t, conn, ObjectTypeAnalogValue, 1, 18.0)
	val := readValue(t, conn, ObjectTypeAnalogValue, 1)
	if !almostEqual(val, 18.0, 0.01) {
		t.Fatalf("setpoint_min: got %f want 18.0", val)
	}
}

func TestWriteProperty_SetpointMax(t *testing.T) {
	_, conn, cleanup := startController(t)
	defer cleanup()

	writeValue(t, conn, ObjectTypeAnalogValue, 2, 30.0)
	val := readValue(t, conn, ObjectTypeAnalogValue, 2)
	if !almostEqual(val, 30.0, 0.01) {
		t.Fatalf("setpoint_max: got %f want 30.0", val)
	}
}

func TestReadProperty_FaultCode(t *testing.T) {
	_, conn, cleanup := startController(t, func(f *testutil.FakeThermostatService) {
		f.S.FaultCode = 7
	})
	defer cleanup()

	val := readValue(t, conn, ObjectTypeAnalogValue, 3)
	if val != 7 {
		t.Fatalf("fault_code: got %f want 7", val)
	}
}

func TestWriteProperty_FaultCode(t *testing.T) {
	_, conn, cleanup := startController(t)
	defer cleanup()

	writeValue(t, conn, ObjectTypeAnalogValue, 3, 42)
	val := readValue(t, conn, ObjectTypeAnalogValue, 3)
	if val != 42 {
		t.Fatalf("fault_code: got %f want 42", val)
	}
}

// --- PresentValue datatype per object type ---
// Each object type uses its BACnet datatype on the wire — Real for Analog,
// Enumerated for Binary Value, Unsigned for Multi-State Value — for both reads
// (encoding) and writes (a mismatched datatype is rejected).

func TestReadProperty_ValueTagsPerObjectType(t *testing.T) {
	_, conn, cleanup := startController(t)
	defer cleanup()

	cases := []struct {
		name    string
		objType uint16
		inst    uint32
		wantTag uint8
	}{
		{"analog is Real", ObjectTypeAnalogValue, 0, objects.TagReal},
		{"binary is Enumerated", ObjectTypeBinaryValue, 0, objects.TagEnumerated},
		{"multistate is Unsigned", ObjectTypeMultiStateValue, 0, objects.TagUnsignedInteger},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			resp := sendAndReceive(t, conn, buildReadProperty(tc.objType, tc.inst, objects.PropertyIdPresentValue))
			if got := complexACKValueTag(t, resp); got != tc.wantTag {
				t.Fatalf("value tag: got %d want %d", got, tc.wantTag)
			}
		})
	}
}

func TestWriteProperty_RejectsMismatchedDatatype(t *testing.T) {
	// A value whose datatype doesn't match the object type is rejected with
	// invalid-data-type, not silently coerced — including a Signed integer to a
	// Multi-State Value (a Multi-State expects Unsigned).
	cases := []struct {
		name    string
		objType uint16
		inst    uint32
		value   objects.APDUPayload
	}{
		{"Real to Multi-State", ObjectTypeMultiStateValue, 0, objects.EncReal(2)},
		{"Signed to Multi-State", ObjectTypeMultiStateValue, 0, encSignedInteger(2)},
		{"Real to Binary", ObjectTypeBinaryValue, 0, objects.EncReal(0)},
		{"Unsigned to Analog", ObjectTypeAnalogValue, 0, objects.EncUnsignedInteger16(25)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, conn, cleanup := startController(t)
			defer cleanup()

			resp := sendAndReceive(t, conn, buildWritePropertyValue(t, tc.objType, tc.inst, tc.value))
			assertErrorResponse(t, resp, ErrorClassProperty, ErrorCodeInvalidDataType)
		})
	}
}

// --- Error cases ---

func TestReadProperty_UnknownObject(t *testing.T) {
	_, conn, cleanup := startController(t)
	defer cleanup()

	// AnalogInput instance 99 does not exist
	resp := sendAndReceive(t, conn, buildReadProperty(objects.ObjectTypeAnalogInput, 99, objects.PropertyIdPresentValue))
	assertErrorResponse(t, resp, objects.ErrorClassObject, objects.ErrorCodeUnknownObject)
}

func TestReadProperty_UnsupportedProperty(t *testing.T) {
	_, conn, cleanup := startController(t)
	defer cleanup()

	// Property 77 (ObjectName) is not PresentValue — not supported
	resp := sendAndReceive(t, conn, buildReadProperty(ObjectTypeAnalogValue, 0, 77))
	assertErrorResponse(t, resp, objects.ErrorClassService, objects.ErrorCodeServiceRequestDenied)
}

func TestWriteProperty_ReadOnlyObject(t *testing.T) {
	_, conn, cleanup := startController(t)
	defer cleanup()

	// AnalogInput 0 (ambient_temperature) is read-only
	resp := sendAndReceive(t, conn, buildWriteProperty(objects.ObjectTypeAnalogInput, 0, objects.PropertyIdPresentValue, 25.0))
	assertErrorResponse(t, resp, objects.ErrorClassService, objects.ErrorCodeServiceRequestDenied)
}

func TestWriteProperty_UnknownObject(t *testing.T) {
	_, conn, cleanup := startController(t)
	defer cleanup()

	resp := sendAndReceive(t, conn, buildWriteProperty(ObjectTypeAnalogValue, 99, objects.PropertyIdPresentValue, 25.0))
	assertErrorResponse(t, resp, objects.ErrorClassObject, objects.ErrorCodeUnknownObject)
}
