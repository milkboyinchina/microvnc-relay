package config

import (
	"fmt"
)

// FindDevice returns a copy of the registered device matching the given ID.
func (c *Config) FindDevice(id string) (DeviceConfig, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for _, d := range c.Devices {
		if d.ID == id {
			return d, true
		}
	}
	return DeviceConfig{}, false
}

// FindDeviceByVirtualPort locates a device configured on the specified virtual port.
func (c *Config) FindDeviceByVirtualPort(port int) (DeviceConfig, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for _, d := range c.Devices {
		if d.VirtualPort == port && d.Enabled {
			return d, true
		}
	}
	return DeviceConfig{}, false
}

// FindDeviceByMode2ID locates a device configured with the given UltraVNC Mode 2 ID.
func (c *Config) FindDeviceByMode2ID(id int) (DeviceConfig, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	for _, d := range c.Devices {
		if d.Mode2ID == id && d.Enabled {
			return d, true
		}
	}
	return DeviceConfig{}, false
}

// ApplyDeviceTransaction validates and persists a candidate device list before
// committing it to memory. A failed validation or write leaves the current
// in-memory configuration untouched.
func (c *Config) ApplyDeviceTransaction(mut DeviceMutation) error {
	c.mu.Lock()
	defer c.mu.Unlock()

	candidate, err := mut(append([]DeviceConfig(nil), c.Devices...))
	if err != nil {
		return err
	}
	if candidate == nil {
		candidate = []DeviceConfig{}
	}

	backup := c.Devices
	c.Devices = candidate
	if err := c.validateLocked(); err != nil {
		c.Devices = backup
		return err
	}

	if c.targetsPath != "" {
		if err := SaveTargetsFile(c.targetsPath, candidate); err != nil {
			c.Devices = backup
			return fmt.Errorf("%w: %v", ErrPersistence, err)
		}
	}

	return nil
}

// GetDevices returns a thread-safe copy of all registered devices.
func (c *Config) GetDevices() []DeviceConfig {
	c.mu.RLock()
	defer c.mu.RUnlock()

	result := make([]DeviceConfig, len(c.Devices))
	copy(result, c.Devices)
	return result
}
