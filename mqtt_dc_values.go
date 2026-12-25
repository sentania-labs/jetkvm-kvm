package kvm

import "fmt"

type dcValuesEntity struct {
	component string
	objectID  string
	payload   haDiscoveryPayload
}

// dcOptional renders a value that may be null. Home Assistant takes "None" as
// unknown.
func dcOptional(field string) string {
	return fmt.Sprintf("{{ value_json.%s if value_json.%s is not none else none }}", field, field)
}

func dcValuesEntities() []dcValuesEntity {
	return []dcValuesEntity{
		{"sensor", "dc_voltage_min", haDiscoveryPayload{
			Name:              "DC Lowest Voltage",
			ValueTemplate:     dcOptional("minVoltage"),
			DeviceClass:       "voltage",
			UnitOfMeasurement: "V",
			StateClass:        "measurement",
		}},
		{"sensor", "dc_voltage_max", haDiscoveryPayload{
			Name:              "DC Highest Voltage",
			ValueTemplate:     dcOptional("maxVoltage"),
			DeviceClass:       "voltage",
			UnitOfMeasurement: "V",
			StateClass:        "measurement",
		}},
		{"sensor", "dc_current_max", haDiscoveryPayload{
			Name:              "DC Highest Current",
			ValueTemplate:     dcOptional("maxCurrent"),
			DeviceClass:       "current",
			UnitOfMeasurement: "A",
			StateClass:        "measurement",
		}},
		{"sensor", "dc_energy", haDiscoveryPayload{
			Name:              "DC Energy",
			ValueTemplate:     dcOptional("energyWh"),
			DeviceClass:       "energy",
			UnitOfMeasurement: "Wh",
			StateClass:        "total_increasing",
		}},
		{"sensor", "dc_voltage_sags", haDiscoveryPayload{
			Name:          "DC Voltage Sags",
			ValueTemplate: dcOptional("sags"),
			StateClass:    "total_increasing",
			Icon:          "mdi:arrow-down-bold",
		}},
		{"binary_sensor", "dc_voltage_sag", haDiscoveryPayload{
			Name:          "DC Voltage Sag",
			ValueTemplate: "{{ 'None' if value_json.sagNow is none else 'ON' if value_json.sagNow else 'OFF' }}",
			DeviceClass:   "problem",
		}},
		{"sensor", "dc_cold_starts", haDiscoveryPayload{
			Name:           "DC Extension Cold Starts",
			ValueTemplate:  dcOptional("coldStarts"),
			StateClass:     "total_increasing",
			Icon:           "mdi:restart",
			EntityCategory: "diagnostic",
		}},
		{"sensor", "dc_last_power_on", haDiscoveryPayload{
			Name:          "DC Last Power-On",
			ValueTemplate: "{{ value_json.lastPowerOn.result if value_json.lastPowerOn else 'unknown' }}",
			Icon:          "mdi:power-plug",
		}},
		{"sensor", "dc_last_install", haDiscoveryPayload{
			Name:           "DC Extension Last Firmware Install",
			ValueTemplate:  "{{ value_json.lastInstall.result if value_json.lastInstall else 'unknown' }}",
			Icon:           "mdi:chip",
			EntityCategory: "diagnostic",
		}},
	}
}

// publishDCValuesDiscovery adds the values to Home Assistant when the firmware
// of the extension reports them, and removes them when it does not. While that
// is unknown, for example because the extension is silent, they stay as they
// are. It ends early when stop is closed.
func (m *MQTTManager) publishDCValuesDiscovery(support string, stop <-chan struct{}) {
	m.dcValuesMu.Lock()
	m.dcValuesSupport = support
	m.dcValuesMu.Unlock()

	if support == dcValuesSupportUnknown {
		return
	}
	device := m.haDeviceInfo()
	for _, entity := range dcValuesEntities() {
		// Each of these can wait for a broker that does not answer, and the
		// port waits for this when it closes.
		select {
		case <-stop:
			return
		default:
		}
		if support != dcValuesSupportSupported {
			m.removeDiscovery(entity.component, entity.objectID)
			continue
		}
		payload := entity.payload
		payload.UniqueID = fmt.Sprintf("jetkvm_%s_%s", m.deviceID, entity.objectID)
		payload.StateTopic = m.topic("dc", "values")
		payload.AvailabilityTopic = m.topic("status")
		payload.AvailTemplate = "{{ 'online' if value_json.online else 'offline' }}"
		payload.Device = device
		m.publishDiscovery(entity.component, entity.objectID, payload)
	}
}

func (m *MQTTManager) removeDCValuesDiscovery() {
	for _, entity := range dcValuesEntities() {
		m.removeDiscovery(entity.component, entity.objectID)
	}
}

const (
	dcValuesSentValues  = "values"
	dcValuesSentNothing = "nothing"
	dcValuesSentRemoved = "removed"
)

// followDCValues publishes the state after a round, and the discovery entries
// when the extension turned out to support the values, or not to. Only the
// goroutine that reads the values calls it, and the port waits for that one
// when it closes, so nothing follows what dropDCValues removes.
func (m *MQTTManager) followDCValues(state DCExtensionState, stop <-chan struct{}) {
	if !m.IsConnected() {
		return
	}
	m.dcValuesMu.Lock()
	changed := state.Support != m.dcValuesSupport
	m.dcValuesMu.Unlock()
	if changed && state.Support != dcValuesSupportUnknown &&
		config.MqttConfig != nil && config.MqttConfig.EnableHADiscovery {
		m.publishDCValuesDiscovery(state.Support, stop)
	}
	select {
	case <-stop:
		return
	default:
	}
	m.publishDCValues(state)
}

// publishDCValues publishes what the DC power extension measured and counted.
// The topic is retained, so values that are not current any more are replaced
// by nulls, and removed when the firmware has none.
func (m *MQTTManager) publishDCValues(state DCExtensionState) {
	send := dcValuesSentValues
	if state.Values == nil {
		send = dcValuesSentNothing
		if state.Support == dcValuesSupportUnsupported || state.Support == dcValuesSupportIncompatible {
			send = dcValuesSentRemoved
		}
	}
	m.dcValuesMu.Lock()
	repeated := send != dcValuesSentValues && send == m.dcValuesSent
	m.dcValuesSent = send
	m.dcValuesMu.Unlock()
	if repeated {
		return
	}
	switch send {
	case dcValuesSentValues:
		m.publish(m.topic("dc", "values"), state.Values, true)
	case dcValuesSentNothing:
		m.publish(m.topic("dc", "values"), &DCExtensionValues{}, true)
	default:
		m.publishString(m.topic("dc", "values"), "", true)
	}
}

// dropDCValues removes the values from the broker once the DC power extension
// is not the active one.
func (m *MQTTManager) dropDCValues() {
	if m.IsConnected() {
		m.publishDCValues(DCExtensionState{Support: dcValuesSupportUnsupported})
	}
}

// resumeDCValues brings the topic up to date after a connect: it may hold
// anything from before.
func (m *MQTTManager) resumeDCValues() {
	m.dcValuesMu.Lock()
	m.dcValuesSent = ""
	m.dcValuesMu.Unlock()
	if link := extPort.dcPower(); link != nil {
		link.values.nudge()
	} else if config.ActiveExtension != "dc-power" {
		m.dropDCValues()
	}
}
