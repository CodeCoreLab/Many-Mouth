// Package devicespec 维护各后端共用的模拟设备规格（Windows 桌面电脑）。
package devicespec

// Spec 是一台模拟电脑的硬件规格。
type Spec struct {
	Model           string
	Manufacturer    string
	CPUManufacturer string
	CPUBrand        string
	CPUFamily       string
	CPUSpeed        float64
	CPUCount        int
	MemoryGB        int
	OSVersion       string
	OSRelease       string
	ScreenWidth     int
	ScreenHeight    int
	GPU             string
	Disk            string
	Cores           int
	Threads         int
}

// Specs 是所有后端共用的模拟设备规格表。
var Specs = []Spec{
	{Model: "83DG", Manufacturer: "LENOVO", CPUManufacturer: "AMD", CPUBrand: "AMD Ryzen 7 5800H with Radeon Graphics", CPUFamily: "Ryzen 7", CPUSpeed: 3.2, CPUCount: 16, MemoryGB: 16, OSVersion: "Windows 11 Pro", OSRelease: "10.0.22631", ScreenWidth: 1920, ScreenHeight: 1080, GPU: "AMD Radeon(TM) Graphics", Disk: "Samsung SSD 980 PRO 1TB", Cores: 8, Threads: 16},
	{Model: "82WM", Manufacturer: "LENOVO", CPUManufacturer: "AMD", CPUBrand: "AMD Ryzen 7 6800H with Radeon Graphics", CPUFamily: "Ryzen 7", CPUSpeed: 3.2, CPUCount: 16, MemoryGB: 16, OSVersion: "Windows 11 Home", OSRelease: "10.0.22631", ScreenWidth: 2560, ScreenHeight: 1440, GPU: "AMD Radeon(TM) Graphics", Disk: "WDC PC SN730 SDBPNTY-512G-1101", Cores: 8, Threads: 16},
	{Model: "20XW", Manufacturer: "LENOVO", CPUManufacturer: "Intel", CPUBrand: "12th Gen Intel(R) Core(TM) i7-1260P", CPUFamily: "Core i7", CPUSpeed: 2.1, CPUCount: 16, MemoryGB: 16, OSVersion: "Windows 11 Pro", OSRelease: "10.0.22631", ScreenWidth: 1920, ScreenHeight: 1200, GPU: "Intel(R) Iris(R) Xe Graphics", Disk: "KIOXIA-EXCERIA G2 SSD", Cores: 12, Threads: 16},
	{Model: "FA507RM", Manufacturer: "ASUSTeK COMPUTER INC.", CPUManufacturer: "AMD", CPUBrand: "AMD Ryzen 7 6800H with Radeon Graphics", CPUFamily: "Ryzen 7", CPUSpeed: 3.2, CPUCount: 16, MemoryGB: 16, OSVersion: "Windows 11 Home", OSRelease: "10.0.22631", ScreenWidth: 2560, ScreenHeight: 1440, GPU: "NVIDIA GeForce RTX 3060 Laptop GPU", Disk: "Micron MTFDKBA512TFK", Cores: 8, Threads: 16},
	{Model: "15-dk2xxx", Manufacturer: "HP", CPUManufacturer: "Intel", CPUBrand: "11th Gen Intel(R) Core(TM) i7-11370H", CPUFamily: "Core i7", CPUSpeed: 3.3, CPUCount: 8, MemoryGB: 16, OSVersion: "Windows 11 Home", OSRelease: "10.0.22000", ScreenWidth: 1920, ScreenHeight: 1080, GPU: "NVIDIA GeForce GTX 1650", Disk: "Samsung SSD 980 PRO 1TB", Cores: 4, Threads: 8},
	{Model: "XPS 15 9520", Manufacturer: "Dell Inc.", CPUManufacturer: "Intel", CPUBrand: "12th Gen Intel(R) Core(TM) i7-12700H", CPUFamily: "Core i7", CPUSpeed: 2.3, CPUCount: 20, MemoryGB: 32, OSVersion: "Windows 11 Pro", OSRelease: "10.0.22631", ScreenWidth: 3456, ScreenHeight: 2160, GPU: "NVIDIA GeForce RTX 3050 Laptop GPU", Disk: "Samsung SSD 980 PRO 1TB", Cores: 14, Threads: 20},
	{Model: "MateBook 14", Manufacturer: "HUAWEI", CPUManufacturer: "Intel", CPUBrand: "13th Gen Intel(R) Core(TM) i7-1360P", CPUFamily: "Core i7", CPUSpeed: 2.2, CPUCount: 16, MemoryGB: 16, OSVersion: "Windows 11 Home", OSRelease: "10.0.22631", ScreenWidth: 2160, ScreenHeight: 1440, GPU: "Intel(R) Iris(R) Xe Graphics", Disk: "KIOXIA-EXCERIA G2 SSD", Cores: 12, Threads: 16},
}
