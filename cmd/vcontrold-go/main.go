package main

import (
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"

	"github.com/yoda-jm/vcontrold-go/internal/config"
	"github.com/yoda-jm/vcontrold-go/internal/errors"
	"github.com/yoda-jm/vcontrold-go/internal/logging"
	"github.com/yoda-jm/vcontrold-go/internal/viessmann"
	"github.com/yoda-jm/vcontrold-go/internal/web"
	"github.com/yoda-jm/vcontrold-go/internal/xml"
)

// singleRead describes the -address / -size probing mode.
type singleRead struct {
	address string // hex address, empty when not in single-read mode
	size    int    // 0 = take the length from vito.xml

	// verifyWrite holds the address to submit to the write-verification
	// protocol. Empty means no verification.
	verifyWrite string
}

func main() {
	cfg, probe, err := parseConfiguration()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	// Apply the log level before anything else speaks, so -verbose covers
	// startup too and not merely what happens after it.
	applyLogLevel(cfg)

	// Missing community XML degrades formatting without preventing reads, so a
	// warning is enough.
	if err := initializeXMLSystems(cfg); err != nil {
		fmt.Printf("Warning: XML initialization issues: %v\n", err)
	}

	// Overrides, though, carry read lengths. Ignoring them quietly would
	// republish truncated counters, so stop instead.
	if err := xml.LoadAddressMappingOverrides(cfg.VitoOverridesXML); err != nil {
		logging.Error("Failed to apply address overrides: %v", err)
		os.Exit(1)
	}

	reader, err := initializeReader(cfg)
	if err != nil {
		logging.Error("Failed to initialize reader: %v", err)
		os.Exit(1)
	}
	defer reader.Close()

	if err := runApplication(reader, cfg, probe); err != nil {
		logging.Error("Application error: %v", err)
		os.Exit(1)
	}
}

// readSingleAddress reads a single parameter by hex address
func readSingleAddress(reader *viessmann.Reader, addressStr string, cfg *config.Config, sizeOverride int) error {
	// Parse the address
	addressStr = strings.TrimPrefix(strings.ToLower(addressStr), "0x")
	address, err := strconv.ParseUint(addressStr, 16, 16)
	if err != nil {
		return errors.Wrap(errors.ErrValidation, fmt.Sprintf("invalid hex address '%s'", addressStr), err)
	}

	fmt.Printf("Reading parameter at address 0x%04X...\n", address)

	// Try to find this address in loaded configuration
	dataPoints := reader.GetDataPoints()
	var foundDataPoint *config.DataPoint
	var foundIndex int

	for i, dp := range dataPoints {
		if dp.Address == uint16(address) {
			foundDataPoint = &dp
			foundIndex = i
			break
		}
	}

	if foundDataPoint != nil {
		// Found in configuration - use existing parameter
		fmt.Printf("Found parameter: %s\n", foundDataPoint.Name)
		fmt.Printf("Type: %s, Size: %d bytes\n", foundDataPoint.DataType, foundDataPoint.Size)

		// The override matters most here: a configured address whose declared
		// length is too short is how a truncated counter shows itself. The
		// type follows the size, or the extra bytes would be read and then
		// dropped. An unchanged size keeps the configured type, which may
		// carry a sign that DataTypeForSize knows nothing about.
		if sizeOverride > 0 && sizeOverride != foundDataPoint.Size {
			foundDataPoint.Size = sizeOverride
			foundDataPoint.DataType = viessmann.DataTypeForSize(sizeOverride)
			fmt.Printf("Using -size override: Type=%s, Size=%d bytes\n", foundDataPoint.DataType, foundDataPoint.Size)
		}

		reading := reader.ReadParameter(*foundDataPoint, foundIndex)

		if reading.Success {
			fmt.Printf("Value: %s\n", reading.FormattedValue)
			if cfg.Verbose {
				fmt.Printf("Raw value: %v\n", reading.RawValue)
				fmt.Printf("Unit type: %s (source: %s)\n", reading.UnitType, reading.UnitSource)
				fmt.Printf("In XML: %t\n", reading.InXML)
			}
		} else {
			fmt.Printf("Error: %s\n", reading.Error)
			return errors.New(errors.ErrCommunication, "parameter reading failed")
		}
	} else {
		// Not found in configuration - derive what we can from vito.xml
		fmt.Printf("Address not found in configuration, resolving from vito.xml...\n")

		size := 2         // Fallback size
		dataType := "Int" // Fallback type
		name := fmt.Sprintf("Unknown_0x%04X", address)
		source := "defaults (address absent from vito.xml)"

		// The XML length is authoritative: guessing two bytes truncates
		// four-byte counters such as getBrennerStunden1.
		if mapping, exists := xml.GetAddressMapping(uint16(address)); exists {
			if mapping.Length > 0 {
				size = mapping.Length
			}
			dataType = viessmann.DataTypeForSize(size)
			if mapping.Description != "" {
				name = mapping.Description
			}
			source = fmt.Sprintf("vito.xml (unit %s)", mapping.Unit)
		}

		// The operator can force the size to probe an address the XML says
		// nothing about, or whose declared length looks wrong.
		if sizeOverride > 0 {
			size = sizeOverride
			dataType = viessmann.DataTypeForSize(size)
			source = "-size override"
		}

		// Create a temporary data point
		tempDP := config.DataPoint{
			Name:     name,
			Address:  uint16(address),
			Size:     size,
			DataType: dataType,
		}

		fmt.Printf("Using %s: Type=%s, Size=%d bytes\n", source, dataType, size)

		reading := reader.ReadParameter(tempDP, -1)

		if reading.Success {
			fmt.Printf("Value: %s\n", reading.FormattedValue)
			if cfg.Verbose {
				fmt.Printf("Raw value: %v\n", reading.RawValue)
				fmt.Printf("Unit type: %s (source: %s)\n", reading.UnitType, reading.UnitSource)
				fmt.Printf("In XML: %t\n", reading.InXML)
			}
		} else {
			fmt.Printf("Error: %s\n", reading.Error)
			return errors.New(errors.ErrCommunication, "parameter reading failed")
		}
	}

	return nil
}

// parseConfiguration handles command line flag parsing and YAML config loading
func parseConfiguration() (*config.Config, singleRead, error) {
	cfg := config.New()

	// Command line flags
	var yamlConfigFile string
	flag.StringVar(&yamlConfigFile, "yaml-config", "", "YAML configuration file (overrides other flags)")
	flag.StringVar(&cfg.Device, "device", "/dev/ttyUSB0", "Serial device to use")
	flag.StringVar(&cfg.ConfigFile, "config", "", "V200KW2 configuration file to parse (supports zip: zipfile.zip:internal/file.txt)")
	flag.StringVar(&cfg.VControlXML, "vcontrol-xml", "", "Path to vcontrold.xml unit definitions")
	flag.StringVar(&cfg.VitoXML, "vito-xml", "", "Path to vito.xml address mappings")
	flag.StringVar(&cfg.VitoOverridesXML, "vito-overrides-xml", "", "Path to machine-specific address overrides applied over vito.xml")
	flag.StringVar(&cfg.WebPort, "port", "8080", "HTTP server port")
	flag.BoolVar(&cfg.WebMode, "web", false, "Start web server instead of CLI")
	flag.BoolVar(&cfg.Verbose, "verbose", false, "Shorthand for -log-level debug")
	flag.StringVar(&cfg.LogLevel, "log-level", "", "Log level: debug, info, warn or error (default info)")

	// Single parameter reading mode
	var probe singleRead
	flag.StringVar(&probe.address, "address", "", "Read single parameter by hex address (e.g., 0x5525)")
	flag.IntVar(&probe.size, "size", 0, "Override read length in bytes for -address (0 = use vito.xml)")
	flag.StringVar(&probe.verifyWrite, "verify-write", "",
		"Exercise the write path at this hex address by rewriting its current value unchanged")

	flag.Parse()

	// Load YAML config if provided (overrides command line flags)
	if yamlConfigFile != "" {
		yamlConfig, err := config.LoadYamlConfig(yamlConfigFile)
		if err != nil {
			return nil, probe, errors.Wrap(errors.ErrConfig, "failed to load YAML config", err)
		}

		// Override config with YAML values
		cfg.Device = yamlConfig.Device
		cfg.ConfigFile = yamlConfig.ConfigFile
		cfg.VControlXML = yamlConfig.VControlXML
		cfg.VitoXML = yamlConfig.VitoXML
		cfg.VitoOverridesXML = yamlConfig.VitoOverridesXML
		cfg.WebPort = yamlConfig.WebPort
		cfg.WebMode = yamlConfig.WebMode
		// The flag wins over the file: someone passing -verbose on the command
		// line is asking for detail now, and having the configuration quietly
		// cancel it makes the flag look broken.
		if !cfg.Verbose {
			cfg.Verbose = yamlConfig.Verbose
		}
		if yamlConfig.LogLevel != "" && cfg.LogLevel == "" {
			cfg.LogLevel = yamlConfig.LogLevel
		}
		cfg.YamlConfigFile = yamlConfigFile
		cfg.YamlConfig = yamlConfig
	}

	// Set default XML paths if not provided
	if cfg.VControlXML == "" {
		cfg.VControlXML = "xml/vcontrold.xml"
	}
	if cfg.VitoXML == "" {
		cfg.VitoXML = "xml/vito.xml"
	}

	// Show configuration if verbose
	if cfg.Verbose {
		fmt.Printf("Configuration:\n")
		fmt.Printf("  Device: %s\n", cfg.Device)
		fmt.Printf("  Config File: %s\n", cfg.ConfigFile)
		fmt.Printf("  VControl XML: %s\n", cfg.VControlXML)
		fmt.Printf("  Vito XML: %s\n", cfg.VitoXML)
		fmt.Printf("  Web Port: %s\n", cfg.WebPort)
		fmt.Printf("  Web Mode: %t\n", cfg.WebMode)
	}

	return cfg, probe, nil
}

// initializeXMLSystems loads XML unit definitions and address mappings
func initializeXMLSystems(cfg *config.Config) error {
	if cfg == nil {
		return errors.New(errors.ErrConfig, "cannot initialize XML systems without a configuration")
	}

	var errorList []string

	// Load XML unit definitions
	if err := xml.LoadUnits(cfg.VControlXML); err != nil {
		errorList = append(errorList, fmt.Sprintf("Could not load XML units from %s: %v", cfg.VControlXML, err))
		fmt.Printf("Warning: Could not load XML units from %s: %v\n", cfg.VControlXML, err)
		fmt.Printf("Continuing with basic unit formatting...\n")
	}

	// Load vito.xml address mappings
	if err := xml.LoadAddressMappings(cfg.VitoXML); err != nil {
		errorList = append(errorList, fmt.Sprintf("Could not load vito.xml from %s: %v", cfg.VitoXML, err))
		fmt.Printf("Warning: Could not load vito.xml from %s: %v\n", cfg.VitoXML, err)
		fmt.Printf("Continuing without address-unit mappings...\n")
	}

	if len(errorList) > 0 {
		return errors.New(errors.ErrConfig, fmt.Sprintf("XML initialization issues: %s", strings.Join(errorList, "; ")))
	}

	return nil
}

// initializeReader creates and configures the Viessmann reader
func initializeReader(cfg *config.Config) (*viessmann.Reader, error) {
	// Initialize Viessmann reader
	reader, err := viessmann.NewReader(cfg.Device)
	if err != nil {
		return nil, errors.Wrap(errors.ErrCommunication, "failed to create Viessmann reader", err)
	}

	// Ask the controller what it is before trusting any address list. A
	// mismatch here explains every later failure at once, which is cheaper
	// than watching parameters fail one by one.
	reportDeviceIdentity(reader)

	// Two possible sources for data points. A DP_Listen datapoint list is still
	// accepted when supplied, but it exists on no public upstream branch, so by
	// default everything is derived from vito.xml, using the addresses the YAML
	// configuration declares.
	switch {
	case cfg.ConfigFile != "":
		if err := reader.LoadConfig(cfg.ConfigFile); err != nil {
			reader.Close()
			return nil, errors.Wrap(errors.ErrConfig, "failed to load config file", err)
		}
	case cfg.YamlConfig != nil:
		specs, err := viessmann.AddressSpecsFromYaml(cfg.YamlConfig)
		if err != nil {
			reader.Close()
			return nil, errors.Wrap(errors.ErrConfig, "failed to collect addresses from YAML config", err)
		}
		if len(specs) > 0 {
			if err := reader.LoadDataPointsFromXML(specs); err != nil {
				reader.Close()
				return nil, errors.Wrap(errors.ErrConfig, "failed to build data points from vito.xml", err)
			}
		}
	}

	// Setup auto refresh if YAML config is available
	if cfg.YamlConfig != nil && cfg.YamlConfig.AutoRefresh.Enabled {
		if err := reader.SetupAutoRefresh(&cfg.YamlConfig.AutoRefresh); err != nil {
			logging.Info("Warning: Failed to setup auto refresh: %v", err)
		} else {
			logging.Info("Auto refresh configured for %d addresses every %s",
				len(cfg.YamlConfig.AutoRefresh.Addresses), cfg.YamlConfig.AutoRefresh.Interval)
		}
	}

	// Setup multi-group refresh if YAML config has refresh groups
	if cfg.YamlConfig != nil && len(cfg.YamlConfig.RefreshGroups) > 0 {
		if err := reader.SetupMultiGroupRefresh(cfg.YamlConfig.RefreshGroups); err != nil {
			logging.Info("Warning: Failed to setup multi-group refresh: %v", err)
		} else {
			enabledGroups := 0
			totalAddresses := 0
			for _, group := range cfg.YamlConfig.RefreshGroups {
				if group.Enabled {
					enabledGroups++
					totalAddresses += len(group.Addresses)
				}
			}
			logging.Info("Multi-group refresh configured: %d enabled groups with %d total addresses",
				enabledGroups, totalAddresses)
		}
	}

	return reader, nil
}

// runApplication handles the main application logic based on mode
func runApplication(reader *viessmann.Reader, cfg *config.Config, probe singleRead) error {
	// Write-path verification: alters no value.
	if probe.verifyWrite != "" {
		return verifyWrite(reader, probe.verifyWrite)
	}

	// Handle single address reading mode
	if probe.address != "" {
		return readSingleAddress(reader, probe.address, cfg, probe.size)
	}

	if cfg.WebMode {
		// Start web server
		server := web.NewServer(reader, cfg)

		// Announce the daemon as offline before dying, so Home Assistant marks
		// its entities unavailable rather than keeping the last retained values
		// and presenting them as live.
		stopping := make(chan os.Signal, 1)
		signal.Notify(stopping, syscall.SIGINT, syscall.SIGTERM)
		go func() {
			sig := <-stopping
			logging.Info("Received %s, shutting down", sig)
			server.Shutdown()
			reader.Close()
			os.Exit(0)
		}()

		fmt.Printf("Starting web server on port %s...\n", cfg.WebPort)
		return server.Start()
	} else {
		// CLI mode
		return runCLIMode(reader, cfg)
	}
}

// runCLIMode handles command line interface mode
func runCLIMode(reader *viessmann.Reader, cfg *config.Config) error {
	fmt.Println("vcontrold-go - Viessmann V200KW2 Reader")
	fmt.Println("Use -web flag to start web interface")

	if cfg.ConfigFile == "" {
		fmt.Println("No config file specified. Use -config flag or -web for web interface.")
		os.Exit(1)
	}

	// Read all parameters once in CLI mode
	readings, err := reader.ReadAll()
	if err != nil {
		return errors.Wrap(errors.ErrCommunication, "failed to read parameters", err)
	}

	fmt.Printf("Successfully read %d parameters:\n", len(readings))
	for _, reading := range readings {
		fmt.Printf("%s (0x%04X): %s\n", reading.Name, reading.Address, reading.FormattedValue)
	}

	return nil
}

// reportDeviceIdentity logs what the controller says it is, and how much that
// identification is worth.
//
// Never fatal: an unrecognised controller may still read perfectly well, since
// the KW protocol does not vary between them. What matters is that the operator
// is told which of the two situations they are in.
func reportDeviceIdentity(reader *viessmann.Reader) {
	info, err := viessmann.IdentifyDevice(reader.GetSerialComm())
	if err != nil {
		logging.Info("Device identification failed: %v", err)
		logging.Info("Continuing anyway; if the readings look wrong, the link itself is the first suspect.")
		return
	}

	reader.SetDeviceInfo(info)
	logging.Info("Controller: %s", info.Describe())
	if info.Notes != "" {
		logging.Info("  %s", info.Notes)
	}

	if info.Support != viessmann.SupportVerified {
		logging.Info("  This project has only been verified against the V200KW2 (0x2098). " +
			"Treat readings from this controller as unconfirmed.")
	}
}

// applyLogLevel turns the configuration into the shared logger's threshold.
//
// -verbose stays as a shorthand for debug, because it is what the flag has
// always meant here; log_level is the finer control.
func applyLogLevel(cfg *config.Config) {
	name := cfg.LogLevel
	if cfg.Verbose && name == "" {
		name = "debug"
	}

	level, err := logging.ParseLevel(name)
	if err != nil {
		logging.Warn("%v; falling back to info", err)
	}
	logging.SetLevel(level)
}
