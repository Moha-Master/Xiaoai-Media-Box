package dlna

import (
	"bytes"
	"fmt"
)

const upnpDeviceNS = "urn:schemas-upnp-org:device-1-0"

var serviceTypes = map[string]string{
	"AVTransport":       "urn:schemas-upnp-org:service:AVTransport:1",
	"RenderingControl":  "urn:schemas-upnp-org:service:RenderingControl:1",
	"ConnectionManager": "urn:schemas-upnp-org:service:ConnectionManager:1",
}

func rootDescription(d Device, base string) []byte {
	escapedName := xmlEscape(d.Name)
	base = stringsTrimRight(base) + "/dlna/" + d.ID + "/"
	var b bytes.Buffer
	fmt.Fprintf(&b, `<?xml version="1.0" encoding="utf-8"?>
<root xmlns="%s">
  <specVersion><major>1</major><minor>0</minor></specVersion>
  <URLBase>%s</URLBase>
  <device>
    <deviceType>urn:schemas-upnp-org:device:MediaRenderer:1</deviceType>
    <friendlyName>%s</friendlyName>
    <manufacturer>Xiaoai Media Box</manufacturer>
    <manufacturerURL>https://github.com/Moha-Master/Xiaoai-Media-Box</manufacturerURL>
    <modelDescription>Xiaoai Media Box DLNA Renderer</modelDescription>
    <modelName>Xiaoai Media Box</modelName>
    <modelNumber>1.0</modelNumber>
    <UDN>%s</UDN>
    <serviceList>
`, upnpDeviceNS, xmlEscape(base), escapedName, xmlEscape(d.UDN))
	for _, name := range []string{"AVTransport", "RenderingControl", "ConnectionManager"} {
		fmt.Fprintf(&b, `      <service>
        <serviceType>%s</serviceType>
        <serviceId>urn:upnp-org:serviceId:%s</serviceId>
        <SCPDURL>%s.xml</SCPDURL>
        <controlURL>control</controlURL>
        <eventSubURL>event</eventSubURL>
      </service>
`, serviceTypes[name], name, name)
	}
	b.WriteString(`    </serviceList>
  </device>
</root>`)
	return b.Bytes()
}

func serviceDescription(name string) []byte {
	var actions []string
	switch name {
	case "AVTransport":
		actions = []string{"SetAVTransportURI", "Play", "Pause", "Stop", "Seek", "GetTransportInfo",
			"GetPositionInfo", "GetMediaInfo", "GetDeviceCapabilities", "GetTransportSettings",
			"GetCurrentTransportActions", "SetNextAVTransportURI", "Next", "Previous"}
	case "RenderingControl":
		actions = []string{"GetVolume", "SetVolume", "GetMute", "SetMute", "ListPresets", "GetPresets"}
	default:
		actions = []string{"GetProtocolInfo", "GetCurrentConnectionIDs", "GetCurrentConnectionInfo"}
	}
	var b bytes.Buffer
	b.WriteString(`<?xml version="1.0" encoding="utf-8"?>` + "\n")
	fmt.Fprintf(&b, `<scpd xmlns="urn:schemas-upnp-org:service-1-0">
  <specVersion><major>1</major><minor>0</minor></specVersion>
  <actionList>
`)
	for _, a := range actions {
		fmt.Fprintf(&b, "    <action><name>%s</name><argumentList></argumentList></action>\n", a)
	}
	b.WriteString(`  </actionList>
  <serviceStateTable></serviceStateTable>
</scpd>`)
	return b.Bytes()
}

func stringsTrimRight(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}
