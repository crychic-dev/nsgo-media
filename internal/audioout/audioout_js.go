package audioout

import "errors"

// errNoDevice is why the web opens no device: the browser's audio is not
// reached from here yet.
var errNoDevice = errors.New("audioout: no audio device on the web")

func open(Fill) (Output, error) { return nil, errNoDevice }

func openIEC(IEC, FillIEC) (Output, error) { return nil, errNoDevice }
