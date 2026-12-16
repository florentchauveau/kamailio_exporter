package main

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	binrpc "github.com/florentchauveau/go-kamailio-binrpc/v3"
	"github.com/prometheus/client_golang/prometheus"
)

/* Sample output

kamcmd> tm.stats
{
        current: 1
        waiting: 0
        total: 9514528
        total_local: 2794613
        rpl_received: 19902190
        rpl_generated: 4965793
        rpl_sent: 19908572
        6xx: 7782
        5xx: 2286589
        4xx: 961055
        3xx: 0
        2xx: 6267549
        created: 9514528
        freed: 9514527
        delayed_free: 0
}
kamcmd> sl.stats
{
        200: 666263
        202: 0
        2xx: 0
        300: 0
        301: 0
        302: 0
        400: 5883
        401: 0
        403: 0
        404: 0
        407: 0
        408: 0
        483: 0
        4xx: 5621
        500: 0
        5xx: 0
        6xx: 0
		xxx: 0
}
kamcmd> core.shmmem
{
        total: 67108864
        free: 61189608
        used: 2590984
        real_used: 5919256
        max_used: 13323296
        fragments: 44546
}
kamcmd> core.tcp_info
{
	readers: 8
	max_connections: 4096
	max_tls_connections: 2048
	opened_connections: 595
	opened_tls_connections: 401
	write_queued_bytes: 0
}
kamcmd dlg.stats_active
{
	starting: 152
	connecting: 674
	answering: 0
	ongoing: 512
	all: 1338
}
kamcmd> ul.db_contacts location
71
*/

// Collector implements prometheus.Collector (see below).
// it also contains the config of the exporter.
type Collector struct {
	URI     string
	Timeout time.Duration
	Methods []string

	scheme      string
	address     string
	statsGroups []string
	mutex       sync.Mutex
	logger      *slog.Logger

	up            prometheus.Gauge
	failedScrapes prometheus.Counter
	totalScrapes  prometheus.Counter
}

// Metric is the definition of a metric.
type Metric struct {
	Kind   prometheus.ValueType
	Name   string
	Help   string
	Method string // kamailio method associated with the metric
}

// MetricValue is the value of a metric, with its labels.
type MetricValue struct {
	Value  float64
	Labels map[string]string
}

// DispatcherTarget is a target of the dispatcher module.
type DispatcherTarget struct {
	URI   string
	Flags string
	SetID int
}

// DMQNode is a node of the dmq module.
type DMQNode struct {
	Host   string
	Port   string
	Status string
	Local  string
}

const (
	namespace = "kamailio"

	// table queried by "ul.db_contacts" (default table of the usrloc module)
	usrlocTable = "location"
)

var (
	// this is used to match codes returned by Kamailio
	// examples: "200" or "6xx" or even "xxx"
	codeRegex = regexp.MustCompile("^[0-9x]{3}$")

	// implemented RPC methods
	availableMethods = []string{
		"tm.stats",
		"sl.stats",
		"core.shmmem",
		"core.uptime",
		"core.tcp_info",
		"dispatcher.list",
		"tls.info",
		"dlg.stats_active",
		"dmq.list_nodes",
		"stats.fetch",
		"ul.db_contacts",
	}

	// methods that make kamailio query its database. They run after the
	// others and their failure is logged without failing the scrape: a
	// database outage must not report kamailio as down.
	databaseMethods = []string{
		"ul.db_contacts",
	}

	metricsList = map[string][]Metric{
		"tm.stats": {
			NewMetricGauge("current", "Current transactions.", "tm.stats"),
			NewMetricGauge("waiting", "Waiting transactions.", "tm.stats"),
			NewMetricCounter("total", "Total transactions.", "tm.stats"),
			NewMetricCounter("total_local", "Total local transactions.", "tm.stats"),
			NewMetricCounter("rpl_received", "Number of reply received.", "tm.stats"),
			NewMetricCounter("rpl_generated", "Number of reply generated.", "tm.stats"),
			NewMetricCounter("rpl_sent", "Number of reply sent.", "tm.stats"),
			NewMetricCounter("created", "Created transactions.", "tm.stats"),
			NewMetricCounter("freed", "Freed transactions.", "tm.stats"),
			NewMetricCounter("delayed_free", "Delayed free transactions.", "tm.stats"),
			NewMetricCounter("codes", "Per-code counters.", "tm.stats"),
		},
		"sl.stats": {
			NewMetricCounter("codes", "Per-code counters.", "sl.stats"),
		},
		"core.shmmem": {
			NewMetricGauge("total", "Total shared memory.", "core.shmmem"),
			NewMetricGauge("free", "Free shared memory.", "core.shmmem"),
			NewMetricGauge("used", "Used shared memory.", "core.shmmem"),
			NewMetricGauge("real_used", "Real used shared memory.", "core.shmmem"),
			NewMetricGauge("max_used", "Max used shared memory.", "core.shmmem"),
			NewMetricGauge("fragments", "Number of fragments in shared memory.", "core.shmmem"),
		},
		"core.uptime": {
			NewMetricCounter("uptime", "Uptime in seconds.", "core.uptime"),
		},
		"core.tcp_info": {
			NewMetricGauge("readers", "Total TCP readers.", "core.tcp_info"),
			NewMetricGauge("max_connections", "Maximum TCP connections", "core.tcp_info"),
			NewMetricGauge("max_tls_connections", "Maximum TLS connections.", "core.tcp_info"),
			NewMetricGauge("opened_connections", "Opened TCP connections.", "core.tcp_info"),
			NewMetricGauge("opened_tls_connections", "Opened TLS connections.", "core.tcp_info"),
			NewMetricGauge("write_queued_bytes", "Write queued bytes.", "core.tcp_info"),
		},
		"dispatcher.list": {
			NewMetricGauge("target", "Target status.", "dispatcher.list"),
		},
		"tls.info": {
			NewMetricGauge("opened_connections", "TLS Opened Connections.", "tls.info"),
			NewMetricGauge("max_connections", "TLS Max Connections.", "tls.info"),
		},
		"dlg.stats_active": {
			NewMetricGauge("starting", "Dialogs starting.", "dlg.stats_active"),
			NewMetricGauge("connecting", "Dialogs connecting.", "dlg.stats_active"),
			NewMetricGauge("answering", "Dialogs answering.", "dlg.stats_active"),
			NewMetricGauge("ongoing", "Dialogs ongoing.", "dlg.stats_active"),
			NewMetricGauge("all", "Dialogs all.", "dlg.stats_active"),
		},
		"dmq.list_nodes": {
			NewMetricGauge("node", "DMQ node status.", "dmq.list_nodes"),
		},
		"stats.fetch": {
			NewMetricGauge("value", "Statistic value.", "stats.fetch"),
		},
		"ul.db_contacts": {
			NewMetricGauge("active", "Contacts not expired in the usrloc database table.", "ul.db_contacts"),
		},
	}
)

// NewMetricGauge is a helper function to create a gauge.
func NewMetricGauge(name string, help string, method string) Metric {
	return Metric{
		prometheus.GaugeValue,
		name,
		help,
		method,
	}
}

// NewMetricCounter is a helper function to create a counter.
func NewMetricCounter(name string, help string, method string) Metric {
	return Metric{
		prometheus.CounterValue,
		name,
		help,
		method,
	}
}

// NewCollector processes uri, timeout, methods and statsGroups, and returns a new Collector.
func NewCollector(uri string, timeout time.Duration, methods string, statsGroups string, logger *slog.Logger) (*Collector, error) {
	c := Collector{}

	c.URI = uri
	c.Timeout = timeout
	c.logger = logger

	parsed, err := url.Parse(c.URI)

	if err != nil {
		return nil, fmt.Errorf("cannot parse URI: %w", err)
	}

	c.scheme = parsed.Scheme
	c.address = parsed.Host

	if c.address == "" {
		// "tcp:localhost:2049" (without slashes) parses into Opaque
		c.address = parsed.Opaque
	}

	if parsed.Scheme == "unix" {
		c.address = parsed.Path
	}

	if c.scheme == "" || c.address == "" {
		return nil, fmt.Errorf(
			`invalid scrape URI "%s": expected "unix:/path/to/socket" or "tcp://host:port"`,
			uri,
		)
	}

	c.Methods = strings.Split(methods, ",")

	for _, method := range c.Methods {
		found := false

		for _, m := range availableMethods {
			if m == method {
				found = true
				break
			}
		}

		if !found {
			return nil, fmt.Errorf(
				`invalid method "%s". available methods are: %s.`,
				method,
				strings.Join(availableMethods, ","),
			)
		}
	}

	for _, group := range strings.Split(statsGroups, ",") {
		group = strings.TrimSpace(group)

		if group == "" {
			continue
		}

		// the group syntax of "stats.fetch" requires a trailing
		// colon (e.g. "script:"), except for "all" and full
		// statistic names (e.g. "script:destination_down")
		if group != "all" && !strings.Contains(group, ":") {
			group += ":"
		}

		c.statsGroups = append(c.statsGroups, group)
	}

	if len(c.statsGroups) == 0 && slices.Contains(c.Methods, "stats.fetch") {
		return nil, errors.New(`method "stats.fetch" requires at least one group in statsGroups`)
	}

	c.up = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace,
		Name:      "up",
		Help:      "Was the last scrape successful.",
	})

	c.totalScrapes = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "exporter_total_scrapes",
		Help:      "Number of total kamailio scrapes",
	})

	c.failedScrapes = prometheus.NewCounter(prometheus.CounterOpts{
		Namespace: namespace,
		Name:      "exporter_failed_scrapes",
		Help:      "Number of failed kamailio scrapes",
	})

	return &c, nil
}

// ExportedName returns a formatted Prometheus metric name, in the form:
// "namespace_method_metric" for gauge
// "namespace_method_metric_total" for counters
// "meth.od" is transformed into "meth_od"
//
// examples: "kamailio_tm_stats_current"
//
//	"kamailio_tm_stats_created_total"
//	"kamailio_sl_stats_200_total"
func (m *Metric) ExportedName() string {
	suffix := m.Name

	if m.Kind == prometheus.CounterValue {
		suffix = m.Name + "_total"
	}

	return fmt.Sprintf("%s_%s_%s",
		namespace,
		strings.Replace(m.Method, ".", "_", -1),
		suffix,
	)
}

// LabelKeys returns the keys of the labels of m
func (m *MetricValue) LabelKeys() []string {
	if len(m.Labels) == 0 {
		return nil
	}

	var list []string

	for key := range m.Labels {
		list = append(list, key)
	}

	// we need to keep the keys and values in a consistent order
	// (a go map does have an order)
	sort.Strings(list)

	return list
}

// LabelValues returns the values of the labels of m
func (m *MetricValue) LabelValues() []string {
	if len(m.Labels) == 0 {
		return nil
	}

	var list []string

	for _, key := range m.LabelKeys() {
		list = append(list, m.Labels[key])
	}

	return list
}

// scrape will connect to the kamailio instance, and push metrics to the Prometheus channel.
func (c *Collector) scrape(ch chan<- prometheus.Metric) error {
	c.totalScrapes.Inc()

	conn, err := net.DialTimeout(c.scheme, c.address, c.Timeout)

	if err != nil {
		return err
	}

	defer conn.Close()

	if err = conn.SetDeadline(time.Now().Add(c.Timeout)); err != nil {
		return err
	}

	for _, method := range scrapeOrder(c.Methods) {
		if _, found := metricsList[method]; !found {
			panic("invalid method requested")
		}

		metricsScraped, err := c.scrapeMethod(conn, method)

		if err != nil {
			if slices.Contains(databaseMethods, method) {
				c.logger.Error("cannot scrape database method", "method", method, "error", err)
				continue
			}

			return err
		}

		for _, metricDef := range metricsList[method] {
			metricValues, found := metricsScraped[metricDef.Name]

			if !found {
				continue
			}

			for _, metricValue := range metricValues {
				metric, err := prometheus.NewConstMetric(
					prometheus.NewDesc(metricDef.ExportedName(), metricDef.Help, metricValue.LabelKeys(), nil),
					metricDef.Kind,
					metricValue.Value,
					metricValue.LabelValues()...,
				)

				if err != nil {
					return err
				}

				ch <- metric
			}
		}
	}

	return nil
}

// scrapeOrder returns methods with the database methods moved to the end.
func scrapeOrder(methods []string) []string {
	var first, last []string

	for _, method := range methods {
		if slices.Contains(databaseMethods, method) {
			last = append(last, method)
		} else {
			first = append(first, method)
		}
	}

	return append(first, last...)
}

// scrapeMethod will return metrics for one method.
func (c *Collector) scrapeMethod(conn net.Conn, method string) (map[string][]MetricValue, error) {
	request := []string{method}

	if method == "stats.fetch" {
		request = append(request, c.statsGroups...)
	} else if method == "ul.db_contacts" {
		request = append(request, usrlocTable)
	}

	records, err := fetchBINRPC(conn, request...)

	if err != nil {
		return nil, err
	}

	if len(records) == 2 && records[0].Type == binrpc.TypeInt && records[0].Value.(int) == 500 {
		return nil, fmt.Errorf(`invalid response for method "%s": [500] %s`, method, records[1].Value.(string))
	}

	// "dmq.list_nodes" returns one struct record per node,
	// unlike the other methods that return a single struct record
	if method == "dmq.list_nodes" {
		return scrapeDMQNodes(records)
	}

	// we expect just 1 record of type map
	if len(records) != 1 {
		return nil, fmt.Errorf(`invalid response for method "%s", expected %d record, got %d`,
			method, 1, len(records),
		)
	}

	// "ul.db_contacts" returns a single number
	if method == "ul.db_contacts" {
		value, err := c.scanValue(method, binrpc.StructItem{Key: "active", Value: records[0]})

		if err != nil {
			return nil, err
		}

		return map[string][]MetricValue{
			"active": {{Value: value, Labels: map[string]string{"table": usrlocTable}}},
		}, nil
	}

	// all other methods implemented in this exporter return a struct
	items, err := records[0].StructItems()

	if err != nil {
		return nil, err
	}

	metrics := make(map[string][]MetricValue)

	switch method {
	case "sl.stats", "tm.stats":
		for _, item := range items {
			value, err := c.scanValue(method, item)

			if err != nil {
				continue
			}

			if codeRegex.MatchString(item.Key) {
				// this item is a "code" statistic, eg "200" or "6xx"
				metrics["codes"] = append(metrics["codes"],
					MetricValue{
						Value: value,
						Labels: map[string]string{
							"code": item.Key,
						},
					},
				)
			} else {
				metrics[item.Key] = []MetricValue{{Value: value}}
			}
		}
	case "tls.info", "core.shmmem", "core.tcp_info", "dlg.stats_active", "core.uptime":
		for _, item := range items {
			// skip fields that are not exported metrics, such as the
			// "now" and "up_since" date strings of "core.uptime"
			if !isDefinedMetric(method, item.Key) {
				continue
			}

			value, err := c.scanValue(method, item)

			if err != nil {
				continue
			}

			metrics[item.Key] = []MetricValue{{Value: value}}
		}
	case "stats.fetch":
		// keys are "group.name", e.g. "script.destination_down"
		for _, item := range items {
			value, err := c.scanValue(method, item)

			if err != nil {
				continue
			}

			group, name, found := strings.Cut(item.Key, ".")

			if !found {
				group, name = "", item.Key
			}

			metrics["value"] = append(metrics["value"], MetricValue{
				Value: value,
				Labels: map[string]string{
					"group": group,
					"name":  name,
				},
			})
		}
	case "dispatcher.list":
		targets, err := parseDispatcherTargets(items)

		if err != nil {
			return nil, err
		}

		if len(targets) == 0 {
			break
		}

		for _, target := range targets {
			mv := MetricValue{
				Value: 1,
				Labels: map[string]string{
					"uri":   target.URI,
					"flags": target.Flags,
					"setid": strconv.Itoa(target.SetID),
				},
			}

			metrics["target"] = append(metrics["target"], mv)
		}
	}

	return metrics, nil
}

// scrapeDMQNodes parses the "dmq.list_nodes" result and returns
// one "node" metric per node, with its properties as labels.
func scrapeDMQNodes(records []binrpc.Record) (map[string][]MetricValue, error) {
	metrics := make(map[string][]MetricValue)

	for _, record := range records {
		items, err := record.StructItems()

		if err != nil {
			return nil, err
		}

		node := DMQNode{}

		for _, item := range items {
			switch item.Key {
			case "host":
				err = item.Value.Scan(&node.Host)
			case "port":
				err = item.Value.Scan(&node.Port)
			case "status":
				err = item.Value.Scan(&node.Status)
			case "local":
				err = item.Value.Scan(&node.Local)
			default:
				continue
			}

			if err != nil {
				return nil, err
			}
		}

		metrics["node"] = append(metrics["node"], MetricValue{
			Value: 1,
			Labels: map[string]string{
				"host":   node.Host,
				"port":   node.Port,
				"status": node.Status,
				"local":  node.Local,
			},
		})
	}

	return metrics, nil
}

// scanValue converts a struct item value to float64, and logs values
// that cannot be converted. Depending on the Kamailio version, values are
// returned as ints or doubles (e.g. core.shmmem, see issue #30).
func (c *Collector) scanValue(method string, item binrpc.StructItem) (float64, error) {
	var value float64

	if err := item.Value.Scan(&value); err != nil {
		c.logger.Error("cannot parse value", "method", method, "key", item.Key, "error", err)
		return 0, err
	}

	return value, nil
}

// isDefinedMetric reports whether key is a defined metric of method.
func isDefinedMetric(method string, key string) bool {
	for _, metric := range metricsList[method] {
		if metric.Name == key {
			return true
		}
	}

	return false
}

// parseDispatcherTargets parses the "dispatcher.list" result and returns a list of targets.
func parseDispatcherTargets(items []binrpc.StructItem) ([]DispatcherTarget, error) {
	var result []DispatcherTarget

	for _, item := range items {
		if item.Key != "RECORDS" {
			continue
		}

		sets, err := item.Value.StructItems()

		if err != nil {
			return nil, err
		}

		for _, item = range sets {
			if item.Key != "SET" {
				continue
			}

			setItems, err := item.Value.StructItems()

			if err != nil {
				return nil, err
			}

			var setID int
			var targets []DispatcherTarget

			for _, set := range setItems {
				if set.Key == "ID" {
					if setID, err = set.Value.Int(); err != nil {
						return nil, err
					}
				} else if set.Key == "TARGETS" {
					destinations, err := set.Value.StructItems()

					if err != nil {
						return nil, err
					}

					for _, destination := range destinations {
						if destination.Key != "DEST" {
							continue
						}

						props, err := destination.Value.StructItems()

						if err != nil {
							return nil, err
						}

						target := DispatcherTarget{}

						for _, prop := range props {
							switch prop.Key {
							case "URI":
								target.URI, _ = prop.Value.String()
							case "FLAGS":
								target.Flags, _ = prop.Value.String()
							}
						}

						targets = append(targets, target)
					}
				}
			}

			if setID == 0 {
				return nil, errors.New("missing set ID while parsing dispatcher.list")
			}

			if len(targets) == 0 {
				continue
			}

			for _, target := range targets {
				target.SetID = setID
				result = append(result, target)
			}
		}
	}

	return result, nil
}

// fetchBINRPC talks to kamailio using the BINRPC protocol.
// The request is a method name, optionally followed by its arguments.
func fetchBINRPC(conn net.Conn, request ...string) ([]binrpc.Record, error) {
	// WritePacket returns the cookie generated
	cookie, err := binrpc.WritePacket(conn, request...)

	if err != nil {
		return nil, err
	}

	// the cookie is passed again for verification
	// we receive records in response
	records, err := binrpc.ReadPacket(conn, cookie)

	if err != nil {
		return nil, err
	}

	return records, nil
}

// Describe implements prometheus.Collector.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	prometheus.DescribeByCollect(c, ch)
}

// Collect implements prometheus.Collector.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	err := c.scrape(ch)

	if err != nil {
		c.failedScrapes.Inc()
		c.up.Set(0)
		c.logger.Error("scrape failed", "error", err)
	} else {
		c.up.Set(1)
	}

	ch <- c.up
	ch <- c.totalScrapes
	ch <- c.failedScrapes
}
