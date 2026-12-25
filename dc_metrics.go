package kvm

import (
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

var (
	dcCurrentGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "jetkvm_dc_current_amperes",
		Help: "Current DC power consumption in amperes",
	})

	dcPowerGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "jetkvm_dc_power_watts",
		Help: "DC power consumption in watts",
	})

	dcVoltageGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "jetkvm_dc_voltage_volts",
		Help: "DC voltage in volts",
	})

	dcStateGauge = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "jetkvm_dc_power_state",
		Help: "DC power state (1 = on, 0 = off)",
	})

	dcMetricsRegistered sync.Once
)

// registerDCMetrics registers the DC power metrics with Prometheus (called once when DC control is mounted)
func registerDCMetrics() {
	dcMetricsRegistered.Do(func() {
		prometheus.MustRegister(dcCurrentGauge)
		prometheus.MustRegister(dcPowerGauge)
		prometheus.MustRegister(dcVoltageGauge)
		prometheus.MustRegister(dcStateGauge)
		prometheus.MustRegister(dcValuesCollector{read: getDCExtensionState})
	})
}

// updateDCMetrics updates the Prometheus metrics with current DC power state values
func updateDCMetrics(state DCPowerState) {
	dcCurrentGauge.Set(state.Current)
	dcPowerGauge.Set(state.Power)
	dcVoltageGauge.Set(state.Voltage)
	if state.IsOn {
		dcStateGauge.Set(1)
	} else {
		dcStateGauge.Set(0)
	}
}

var (
	dcMinVoltageDesc  = prometheus.NewDesc("jetkvm_dc_voltage_min_volts", "Lowest DC voltage since the values were cleared", nil, nil)
	dcMaxVoltageDesc  = prometheus.NewDesc("jetkvm_dc_voltage_max_volts", "Highest DC voltage since the values were cleared", nil, nil)
	dcMaxCurrentDesc  = prometheus.NewDesc("jetkvm_dc_current_max_amperes", "Highest DC current since the values were cleared", nil, nil)
	dcSagsDesc        = prometheus.NewDesc("jetkvm_dc_voltage_sags_total", "DC voltage sags since the values were cleared", nil, nil)
	dcSagNowDesc      = prometheus.NewDesc("jetkvm_dc_voltage_sag", "DC voltage sag right now (1 = yes, 0 = no)", nil, nil)
	dcEnergyDesc      = prometheus.NewDesc("jetkvm_dc_energy_watt_hours_total", "DC energy delivered since the values were cleared, in watt-hours", nil, nil)
	dcStartsDesc      = prometheus.NewDesc("jetkvm_dc_extension_starts_total", "Starts of the DC extension firmware", nil, nil)
	dcColdStartsDesc  = prometheus.NewDesc("jetkvm_dc_extension_cold_starts_total", "Starts of the DC extension after it lost its supply", nil, nil)
	dcLastPowerOnDesc = prometheus.NewDesc("jetkvm_dc_last_power_on_confirmed", "Whether a load followed the last DC power-on (1 = yes, 0 = no)", nil, nil)
	dcLastInstallDesc = prometheus.NewDesc("jetkvm_dc_extension_last_install_info", "How the last firmware install of the DC extension ended", []string{"result"}, nil)
)

// dcValuesCollector reports the values of the DC extension. A value that is
// not known has no sample, rather than a wrong one.
type dcValuesCollector struct {
	read func() DCExtensionState
}

func (dcValuesCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, desc := range []*prometheus.Desc{
		dcMinVoltageDesc, dcMaxVoltageDesc, dcMaxCurrentDesc, dcSagsDesc, dcSagNowDesc, dcEnergyDesc,
		dcStartsDesc, dcColdStartsDesc, dcLastPowerOnDesc, dcLastInstallDesc,
	} {
		ch <- desc
	}
}

func (c dcValuesCollector) Collect(ch chan<- prometheus.Metric) {
	values := c.read().Values
	if values == nil {
		return
	}
	number := func(desc *prometheus.Desc, kind prometheus.ValueType, value *float64) {
		if value != nil {
			ch <- prometheus.MustNewConstMetric(desc, kind, *value)
		}
	}
	count := func(desc *prometheus.Desc, value *int64) {
		if value != nil {
			ch <- prometheus.MustNewConstMetric(desc, prometheus.CounterValue, float64(*value))
		}
	}
	flag := func(desc *prometheus.Desc, on bool) {
		value := 0.0
		if on {
			value = 1
		}
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value)
	}

	number(dcMinVoltageDesc, prometheus.GaugeValue, values.MinVoltage)
	number(dcMaxVoltageDesc, prometheus.GaugeValue, values.MaxVoltage)
	number(dcMaxCurrentDesc, prometheus.GaugeValue, values.MaxCurrent)
	number(dcEnergyDesc, prometheus.CounterValue, values.EnergyWh)
	count(dcSagsDesc, values.Sags)
	count(dcStartsDesc, values.Starts)
	count(dcColdStartsDesc, values.ColdStarts)
	if values.SagNow != nil {
		flag(dcSagNowDesc, *values.SagNow)
	}
	if on := values.LastPowerOn; on != nil && (on.Result == "confirmed" || on.Result == "unconfirmed") {
		flag(dcLastPowerOnDesc, on.Result == "confirmed")
	}
	if values.LastInstall != nil {
		ch <- prometheus.MustNewConstMetric(dcLastInstallDesc, prometheus.GaugeValue, 1, values.LastInstall.Result)
	}
}
